// Package mir compiles the JIT's SSA (internal/jit/ssa) to machine code:
// it orders blocks, computes liveness, allocates registers by linear scan and
// selects instructions, then encodes them (internal/jit/asm). What every
// architecture shares is here (core); each has its code generator
// (amd64.go, arm64.go). Plain code over clever code, verified against the
// SSA evaluator (ssa.EvaluateHeap).
package mir

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"runtime"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/crash"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// core is a function's analysis and allocation, which code generators for
// every architecture share.
type core struct {
	f   *ssa.Func
	enc abi.Encoding
	// opts are the switches the compile runs with (Options).
	opts Options
	// ways is what checkWays checks, in a compile that checks (checks), or nil.
	ways *wayLog
	// filled is how far the filling is, where the compile has one (Fill).
	filled filling
	// goFrames is the state of the call of Go being laid, where Go makes the
	// frames of the inlined frames the call is made from by it, for checkWays;
	// nil for any other.
	goFrames *abi.CallState
	// noElements says the code left out a check of the realm's array
	// prototypes for elements (noElementsDep): Code's NoElements.
	noElements bool
	// cells are the validity cells of the prototype chains the code takes
	// as compiled without comparing their layouts (chainDep): Code's
	// Cells.
	cells []uintptr
	// emitted is the value the emission has come to, for a crash's report
	// (recovered).
	emitted *ssa.Value
	// told lists the objects the collector is known to have heard
	// of on the path to the current instruction (isTold).
	told []*ssa.Value
	// inside are the shapes whose objects' values the code takes to be in
	// the objects (insideDep): Code's Inside. insideCases counts the
	// shapes' cases of property operations on an object's own properties
	// made so, and those that load where the values are.
	inside      []uintptr
	insideCases [2]int32
	// broken is Code's Broken.
	broken *[2]uint32
	order  []*ssa.Block
	// phiBlocks are the blocks of order that begin with phis, in order,
	// found once after allocate's scan: the passes after it that look at
	// the phis and their edges (coalesceRegs, coalesceLocalPhis) walk them
	// alone, rather than each walking every block.
	phiBlocks []*ssa.Block
	// The block graph stays fixed throughout a compile.
	domPre, domPost []int
	// lazy values have no location: constants used only by frame states,
	// and boxes used only by frame states and returns, which are
	// rematerialized where needed. lazy, locs and hasLoc are by value ID.
	lazy []bool
	// useFlags records which entry loads an exit or a phi needs outside their
	// original frame slot.
	useFlags []byte
	// pairAt is where the value of the property whose guard was emitted last
	// lies from pairBase (pairedCell).
	pairAt int32
	// intOther counts uses that cannot run a conversion in scratch.
	intOther []int32
	// fused values are computed by the branch that ends their block, as a
	// compare and a conditional jump, rather than where they are, as a
	// boolean (findFused). Each is lazy too.
	fused  []bool
	locs   []loc
	hasLoc []bool
	// exitView has loc give a split value's slot (loc's split), as what
	// reads a frame state does -- an exit, its description, a call's
	// records and the callee's arguments it copies from its state --
	// where the rest of the code is given its register.
	exitView bool
	// origin is each tagged value's (ssa.Origins): the slot an exit looks
	// in for the reference the value may be.
	origin ssa.OriginMap
	// The target's register classes and local scratch constraints.
	registerFile
	// stackFirst indexes the DX loans of each block in scan order. The
	// emitter can lay out deferred blocks after their successors.
	stackFirst []int32
	stackRuns  []stackRun
	// localPhi marks local phi inputs placed by block liveness for checkAllocation.
	localPhi []bool
	// spills counts the spill slots the allocation took (Code's Spills).
	spills int
	// keeps counts the keep cells the code uses (colorKeeps), the frame's
	// from keepBase on.
	keeps int
	// used are the registers the allocation gave a value, by number: the
	// general ones, then the floating-point ones. Only these hold values an
	// exit or a call of Go must keep (usedRegs).
	used     [2]uint64
	usedList [2][]int
	// ws is the workspace the compile takes its tables from, or nil.
	ws *Workspace
	// sched is phiSchedule's lists, reused from edge to edge: the
	// workspace's, kept from compile to compile, or the core's own.
	sched *schedule
	own   schedule
	// saves are, for each native call (ssa's OpCall), the values live
	// across it that are in registers, which it saves to slots of their own
	// and restores after: the callee uses every register, as V8's code's
	// callees use the caller-saved ones. A call's are
	// saves[saveAt[2*ID]:saveAt[2*ID+1]] (savesOf), nil saveAt for none.
	saves  []saved
	saveAt []int
	// exitFrame is what exitDescriptor's descriptions share (abi.ExitFrame),
	// its slots and words each once, found again by exitHead and
	// exitWords; exitDescs are the descriptions, carved from blocks, as
	// the code keeps them all as long: each block twice the last, up to a
	// limit, so a small function takes little. exitHead is, by a hash of
	// an entry (exitHash), 1 plus the index in the frame's Slots of the
	// last added of its chain, or 0, and exitNext, by entry, 1 plus that of
	// the next in its chain, or 0: as many chains as entries at least,
	// made again twice as many as they fill (exitRehash). A map had hashed
	// every entry -- a twentieth of a compile's time in the backend -- and
	// chains by slot had grown with every entry of a slot, each new one
	// compared with all its slot's: four million comparisons in a run of
	// Typescript's compiles.
	exitFrame *abi.ExitFrame
	// encp is the encoding the code keeps (encoding).
	encp *abi.Encoding
	// exitInlineLast is where the last description's run of the frame's
	// inlined callees starts (ExitFrame's Inlines), or -1.
	exitInlineLast int
	// exitInlRuns are the runs of the frame's Inlines the exits'
	// descriptions share, over the whole frame (exitInlines), found again
	// by exitInlHead: by a hash of a run (exitInlHash), 1 plus the index
	// in exitInlRuns of the last added of its chain, or 0, the chain
	// going on through each run's next: a power of two of chains, at
	// least twice as many as runs, made again twice as many as they fill
	// (exitInlRehash). A call's state's runs (share false) are not among
	// them. Both are the workspace's, where there is one, kept from
	// compile to compile (exitLayout, finishExits).
	exitInlHead []int32
	exitInlRuns []exitInlRun
	exitHead    []int32
	exitNext    []int32
	// exitNodes are what exitNode found of each node of the states'
	// slots, by its ID, and exitKids its list of a node's entries as it
	// makes them.
	exitNodes []exitNodeInfo
	exitKids  []uint32
	// callShare is what native calls' long states share, nil until one
	// has.
	callShare *callShare
	// header is, by abi.LevelWord, the slot past the operands' first that
	// holds the level's header word, or -1 where the code keeps none, and
	// headerSlots how many slots the header takes past the native calls'
	// records (headerBase), its core the last (layHeader).
	header      [abi.NumLevelWords]int32
	headerSlots int
	// regHomes is, by register, the home a register past the parameters of
	// a frame a native call enters with them alone has (layRegHomes), its
	// index past the frame's values (valuesEnd), or -1: nil where none has
	// one. nRegHomes counts them.
	regHomes  []int32
	nRegHomes int
	// homeEvery marks, by register, a home every entry Go makes copies
	// (homesIn): one a slot's address or a load past the entries reads.
	// homeMark is homesIn's answer, made anew for each entry.
	homeEvery, homeMark []bool
	// homesKept and entryHomesKept are keptHomes', made once.
	homesKept      []int32
	entryHomesKept []abi.EntryHome
	// nativeCalls says the code makes native calls, each with its frame
	// record in the frame's last two slots (recordBase).
	nativeCalls bool
	// walk walks the states' slots' nodes (findLazy, allocate): the
	// workspace's, kept from compile to compile, or the core's own.
	walk      *ssa.SlotWalk
	ownWalk   ssa.SlotWalk
	exitWords map[uint64]int32
	exitDescs []abi.ExitDescriptor
	// calls are the descriptions of the native calls' states (callState),
	// which the code keeps (Code.Calls); goCalls its calls of Go's
	// (goState).
	calls []*abi.CallState
	// callSlab and goSlab are where the calls' states are carved from, as
	// exitDescs, and cs what their records are built with.
	callSlab []abi.CallState
	goSlab   []abi.GoCallState
	goLeft   int // how many of goSlab's are expected yet (expectGoStates)
	// mapSlab and mapWords are where the calls' maps are (keepMap), and
	// usesAt has, by value ID, 1 plus where in the table's uses the value's
	// begin (sortUses), or 0.
	mapSlab  []abi.SafepointMap
	mapWords []uint64
	usesAt   []int32
	// goWritten is goState's answer of which operands a call writes
	// itself, reused from call to call: good until the next goState.
	goWritten []bool
	cs        *callScratch
	goCalls   []*abi.GoCallState
	// hdrCallTarget, hdrCallCallee, hdrTailsSelf, hdrAwaits and hdrNumberOutCtx
	// are what the code does that the level's header lays words for
	// (noteHeaderOp, layHeader) and whether numberSlotAddr needs a runtime
	// context-vs-frame base check.
	hdrCallTarget, hdrCallCallee, hdrTailsSelf, hdrAwaits, hdrNumberOutCtx bool
	// recNext is where decidedRecords looks first for a call's records
	// among the call scratch's ranges: past the last call's it found.
	recNext int
	// recRefs and recNums are the slots past the keep cells the frame
	// keeps for the records the native calls write themselves: the ref
	// records' first, then the number-only records' (decideRecords).
	recRefs, recNums int
	// exitLaid says the exits' frame (exitLayout) has its layout, which
	// is made once the frame's is: before, exitTables makes its tables
	// alone, for the constants the records' descriptions name.
	exitLaid bool
	// savers are allocate's calls and values that go live that save what
	// lives across them (saveAt), in their order.
	savers []*ssa.Value
	// ivs are allocate's intervals, by value ID: of a value with a
	// location, its own.
	ivs []interval
	// vpos and bstart are allocate's linear-scan positions by value ID and
	// block ID; safePos and safeAtBlock record the active emission position
	// for building SafepointMap masks on GoCallState and CallState.
	vpos        []int
	bstart      []int
	safePos     int
	safeAtBlock bool
	// keepIvs are the stretches that the keep cells' words are read in, each
	// of cell spill, in the order they begin (colorKeeps).
	keepIvs []keepIv
	// places is the most places there are, and mapBlock where in order
	// blockAtPos found the last place's block.
	places, mapBlock int
	// mapNotes is what each map made names, for checkMaps.
	mapNotes []mapNote
	mapsMade int // the maps made, for checksMap
	// wantedRef is wantedAt found by other means, while the allocations are
	// checked (refIntervals), which each map is made again by.
	wantedRef func(x *ssa.Value, p int, past bool) bool
	// spillAt is 1 plus spillBase, once the registers' homes are laid
	// (layRegHomes), or 0.
	spillAt int
	// scanSt is what allocate's hints and its scan share (scanState).
	scanSt scanState
	// sc is the allocation's spill classes (newSpillClasses), made in
	// place once a compile: at most one is live, which the core's next
	// compile overwrites.
	sc spillClasses
	// dropped marks, by value ID, the native calls whose results nothing
	// uses (resultDropped).
	dropped []bool
	// budgets are the loops whose back edges count the back-edge budget
	// in a register (findBudgets), and budgetOf, by block ID, 1 plus the
	// index of the one a block is in, or 0.
	budgets  []budget
	budgetOf []int
	// everyTurn marks, by block ID, the blocks on every turn of the
	// budgets' loops with calls of Go (turnOrder's everyTurn), whose reads
	// alone loopReads takes for such a loop; nil where there is none.
	everyTurn []uint8
	// c2s are the loops whose back edges poll by their induction variable
	// where they do not count in a register (c2Head), and c2Of, by block
	// ID, 1 plus the index of the one a block is in, or 0.
	c2s  []c2Loop
	c2Of []int
	// c2Bud is what c2Check found first of a budget loop's ways (c2Why).
	c2Bud string
	// c2Off are the headers, by block ID, of the loops an earlier emission
	// of the function found to leave their count by a way C2 does not
	// charge (c2Check), which this one has poll without it.
	c2Off []int
	// heldCells are the cells, an element's, a property's, a cursor's, a
	// captured binding's of a function called, whose holder a keep cell may
	// hold (keepHeld), in order, met with the uses: colorKeeps keeps those
	// keep cells while what was read from the cells is live.
	heldCells []*ssa.Value
	// srcUses are, in pairs, an operation and a source or an address it has
	// as an operand, phis' left out, met with the uses: what sourceReads goes
	// by, in place of a walk of every operand of its own.
	srcUses []*ssa.Value
	// steps counts the compile's steps in the loops whose length is not
	// the item's own -- a block's predecessors, a loop's blocks -- for the
	// test that the compile's work is linear (Times' Steps).
	steps int
	// masks are loopMasks's.
	masks valueSet
	// rehomes are, by block ID, what a loop header's polls let Go write
	// into the frame (findRehomes), nil where nothing, in the workspace's
	// table if there is one (Workspace's rehomesBuf); rehomeStack is
	// rehomeFollow's where there is no workspace (else the workspace's).
	rehomes     []*rehomePlan
	rehomeStack []*ssa.Value
	// snapRegs and snapRegsBuf cache snapshotRegs for the compile.
	snapRegs    []uint8
	snapRegsBuf [32]uint8
	snapRegsSet bool
}

// noBudget is a cold path's budget where none was set for it
// (setBudget): it takes the budget in force as it is emitted.
const noBudget = -2

// budget is an innermost loop that makes no native call, its calls if any
// all of Go (findBudgets, goCallOnly): its back
// edges count the interpreter's back-edge budget (abi.Context's BackEdges)
// in a register of its own, loaded where the loop is entered and stored
// back wherever Go may read it -- before a call of Go, at an exit, where
// the loop is left -- rather than decrementing the counter in memory each
// time round: a store and a load on every turn's critical path, which
// store-to-load forwarding made the bound of tight loops (loop_sum's
// several cycles a turn), and whose cost hung on where the loop landed.
// v is the register's value, made for the allocator (no SSA value): if it
// is spilled, the loop counts in memory as any other. Every way into and
// out of the loop's code keeps the count by construction -- every call of
// Go goes through goLeave and goBack, every exit's stub through
// budgetReal, every edge out and every block that leaves the code through
// budgetFlush -- which the emission check proves where CheckBudgets says
// (c2Check).
type budget struct {
	header *ssa.Block
	v      *ssa.Value
	// body is the loop's blocks, those whose loopBudget is the loop's:
	// what the allocator's walks of a loop's blocks take (the budget's
	// interval, loopReads), not every block of the function.
	body []*ssa.Block
	// calls says the loop makes calls of Go (goCallOnly): its register
	// goes to no value its every turn reads (the allocator's held), its
	// body's blocks on every turn marked in the core's everyTurn.
	calls bool
}

// budgetReg is the register b counts in, or -1 if it counts in memory.
func (c *core) budgetReg(b int) int {
	if b < 0 {
		return -1
	}
	if l, ok := c.loc(c.budgets[b].v); ok && l.reg >= 0 {
		return l.reg
	}
	return -1
}

// loopBudget is the budget loop block b is in, or -1.
func (c *core) loopBudget(b *ssa.Block) int {
	if b.ID < len(c.budgetOf) {
		return c.budgetOf[b.ID] - 1
	}
	return -1
}

// loopReads is, by value ID for the function's nf values, a mask of the
// budget loops (of the first 64) whose blocks' operations or controls
// read the value: of a loop with calls of Go, its blocks on every turn
// alone (everyTurn), as a read on some turns, beside a call of Go there,
// may cost a load (the allocator's held and idleAcross).
func (c *core) loopReads(nf int) []uint64 {
	read := c.words(nf)
	for k, bu := range c.budgets[:min(len(c.budgets), 64)] {
		bit := uint64(1) << k
		for _, b := range bu.body {
			if bu.calls && c.everyTurn[b.ID] == 0 {
				continue
			}
			c.steps += len(b.Values)
			for _, v := range b.Values {
				for _, a := range v.Args {
					read[a.ID] |= bit
				}
			}
			if b.Control != nil {
				read[b.Control.ID] |= bit
			}
		}
	}
	return read
}

// findBudgets finds the loops that count their budget in a register
// (budget): each loop's body -- the blocks its header reaches that reach
// one of its back edges without passing it -- that holds no other loop's
// header, no native call (an OpCall whose sites are not all of Go,
// goCallOnly), no call in tail position, whose own poll counts in memory,
// and no call of Go made on every turn (goEachCall, everyTurn), which
// would store the register back on every turn: blocks whose code reads or
// writes the counter but for the calls of Go, the ones a call makes or any
// other operation does, which goLeave stores it back around. A loop C2
// takes whose calls are awaits keeps C2, which polls with no store at
// all.
//
// The bodies of the loops with no other header in them come from one
// search over the function, and a second where the first asks for it
// (innerLoops), not a walk of each loop's own: a loop's walk takes in the
// loops inside it, and a nest of d loops had walked d²/2 loops' blocks to
// find that only the innermost may count in a register.
func (c *core) findBudgets() {
	f := c.f
	if c.ws != nil {
		c.budgets, c.c2s = c.ws.budgets[:0], c.ws.c2s[:0]
		defer func() { c.ws.budgets, c.ws.c2s = c.budgets[:0], c.c2s[:0] }()
	}
	n := c.innerLoops()
	var chains chainTables
	if c.ws != nil {
		chains = c.ws.chains
		defer func() {
			chains.in, chains.h = nil, nil
			clear(chains.post[:cap(chains.post)])
			clear(chains.dfs[:cap(chains.dfs)])
			c.ws.chains = chains
		}()
	}
	for _, h := range f.Blocks[n.first:] {
		if !h.LoopHeader {
			continue
		}
		// h's component has a header, h, so it is listed; it is h's body
		// where it has no other header and nothing comes into it from
		// outside (open). Two such bodies are two components: no block is
		// in two.
		r := n.star[h.ID]
		k := foundComp(r)
		comp := n.comps[k]
		if comp.header < 0 || n.members[comp.header] != h || comp.open {
			continue
		}
		body := n.members[comp.start:n.end(k)]
		// One scan of the body says whether it may count its budget in a
		// register -- no native call, calls of Go alone (goCallOnly) -- and
		// whether C2 may take it (c2Loop): no call but an await, and
		// entered where it may be charged.
		l, c2 := c2Head(h, n.star, r)
		ok, calls, ordered := true, false, false
		for _, b := range body {
			c.steps += len(b.Values)
			if c2 && l.c2Entered(b, n.star, r) {
				c2 = false
			}
			for _, v := range b.Values {
				switch {
				case v.Op == ssa.OpTailSelf, v.Op == ssa.OpCall && !goCallOnly(v):
					ok = false
				case v.Op == ssa.OpCall:
					calls = true
					if ok && goEachCall(v) {
						// A call of Go on every turn has the register
						// stored back on every turn, by its stub, out of
						// line and back: the turn touches the counter in
						// memory all the same, and the register adds the
						// jumps (microbench's int_to_string and
						// float_toString, 1.5 and 2.5% slower with it). A
						// push, a pop, an allocation the code makes in
						// place calls Go on its slow way alone (array_push,
						// 2.4% faster with the register). The header runs
						// on every turn, with no order made.
						if b != h && !ordered {
							c.turnOrder(h, n.star, r, &chains)
							ordered = true
						}
						ok = b != h && !chains.everyTurn(b)
					}
				default:
					continue
				}
				if c2 = c2 && c2Await(v); !c2 && !ok {
					break
				}
			}
			if !ok && !c2 {
				break
			}
		}
		if c2 && calls {
			// C2 where it fits, before the register: the loop's calls are
			// awaits, whose suspension leaves it.
			ok = false
		}
		if c2 {
			// The budget loop it is, if it is one, is the next.
			l.budget = len(c.budgets)
			c.addC2(l, body)
		}
		// The body's blocks are those whose mark in the table is h's.
		if !ok || c.opts.NoBudgetRegs || c.turnChain(h, body, n.star, r, &chains) >= counterChain {
			if c2 {
				c.c2s[len(c.c2s)-1].budget = -1
			}
			continue
		}
		if c.budgetOf == nil {
			c.budgetOf = c.ints(numBlocks(f))
		}
		if calls {
			// The blocks on every turn, whose reads the budget's register
			// may not cost a load (held).
			if !ordered {
				c.turnOrder(h, n.star, r, &chains)
			}
			if c.everyTurn == nil {
				c.everyTurn = c.bytes(numBlocks(f))
			}
			for _, b := range body {
				c.steps++
				if b == h || chains.everyTurn(b) {
					c.everyTurn[b.ID] = 1
				}
			}
		}
		c.budgets = append(c.budgets, budget{header: h, body: body, calls: calls})
		for _, b := range body {
			c.budgetOf[b.ID] = len(c.budgets)
		}
	}
	if c.ws != nil {
		c.ws.budgetStack, c.ws.budgetPath, c.ws.budgetBody = n.stack[:0], n.path[:0], n.members[:0]
		c.ws.budgetComps, c.ws.budgetOuts = n.comps[:0], n.outs[:0]
	}
	if verifyBudgets {
		c.checkBudgets()
	}
	// Each loop's register a value of its own, made once the loops are
	// known, from the workspace's: no value made for each.
	var vals []ssa.Value
	if c.ws != nil {
		vals = c.ws.budgetVals
	}
	if cap(vals) < len(c.budgets) {
		vals = make([]ssa.Value, len(c.budgets))
	}
	vals = vals[:len(c.budgets)]
	for i := range c.budgets {
		vals[i] = ssa.Value{ID: f.NumValues() + i, Type: ssa.Int64}
		c.budgets[i].v = &vals[i]
	}
	if c.ws != nil {
		c.ws.budgetVals = vals
	}
}

// loopSearch is innerLoops' answer, and its searches' state.
type loopSearch struct {
	// first is where the function's first loop header is in its blocks,
	// or their count.
	first int
	// star is, by block ID, what the search of the graph without the
	// edges into a header that are not back edges found of the block: 0
	// where it did not come to it, its component otherwise (found).
	star []int
	// members holds the blocks of each component with a header in it, one
	// after another; comps says where each one's are.
	members []*ssa.Block
	comps   []loopComp
	// outs are the edges into a component from a block of another that a
	// header reaches in that graph (found), each of which may make a body
	// more than its header's component.
	outs []loopEdge
	// stack holds the blocks a search has left whose components are not
	// found yet, and path the blocks it is in, each with where it is in
	// the block's predecessors; count numbers the blocks it comes to, and
	// ncomp the whole graph's components it finds.
	stack        []*ssa.Block
	path         []loopFrame
	count, ncomp int
}

// loopComp is a component with a header in it: its blocks are members'
// from start to the next one's (end), and header is where its header is
// in members, -1 where it has more than one. It is open where a body holds
// more than it (innerLoops).
type loopComp struct {
	start, header int32
	open          bool
}

// end is where the blocks of comps[k] end in members.
func (n *loopSearch) end(k int) int {
	if k+1 < len(n.comps) {
		return int(n.comps[k+1].start)
	}
	return len(n.members)
}

// loopFrame is a block a search is in: i is its next predecessor; root,
// that it reaches no block the search came to before it and has not left;
// behind, that a header reaches it, or a block of its component, in the
// star graph (innerLoops).
type loopFrame struct {
	b            *ssa.Block
	i            int32
	root, behind bool
}

// loopEdge is the edge into to from its i'th predecessor.
type loopEdge struct {
	to *ssa.Block
	i  int
}

// A search's table holds, by block ID, 0 for a block it has not come to;
// while the block's component is not found, the least of the numbers of
// the blocks the search came to that the block reaches and that are not
// yet in a component, at first its own (Pearce's variant of Tarjan's
// search, a table where Tarjan's has two); and the block's component, once
// it is found, as a negative number. Of the first search's (star), that
// number says the component's index in comps, or none for a component
// with no header, and whether a header reaches it (behind): found(comp,
// behind), comp -1 for none.
func found(comp int, behind bool) int {
	x := 2 * (comp + 1)
	if behind {
		x++
	}
	return -2 - x
}

func foundComp(r int) int { return (-r-2)>>1 - 1 }

func foundBehind(r int) bool { return (-r-2)&1 != 0 }

// foundAhead is whether a block the star search found no header reaches:
// r, its entry in the table, is found(_, false).
func foundAhead(r int) bool { return r < 0 && (-r-2)&1 == 0 }

// innerLoops finds the loops whose bodies hold no other loop's header, and
// their bodies, in time linear in the function: a search for strongly
// connected components, a look at some of the edges into them from
// outside, and, if one of those asks, a second search.
//
// Of a loop of header h whose body holds no other header, the body is the
// component of h in the graph without the edges into a header that are not
// its back edges (star): its paths from h and back to h's back edges are
// that graph's, none entering a header but h, and h by a back edge. And
// any loop's body holds the star component of its header: a path of the
// star graph from h to a block, and from it back to h, the first time it
// reaches h, by one of h's back edges. So where the star component holds
// another header, the body does. Where it holds none, the body is more than
// the component only if a block reached from h, of h's component in the
// function's graph (whole), comes into the star component other than at h,
// or is a back edge's source outside it: the first block outside the star
// component on a way back from a block of the body to h's back edge.
//
// Such a block p is of h's whole component only if h reaches it, by a path
// that enters a header other than by a back edge -- a path of the star graph
// would put p in h's star component -- and so p is reached from the last
// header it enters by a path of the star graph: a header reaches p in the
// star graph (behind). The search finds that as it finds the components,
// over predecessors: a component is behind where it has a header in it, or
// an edge into it comes from a component that is. Only the edges into a
// component from one behind are noted (outs), and only one of those into a
// component of one header asks for the second search: none in a function
// of one loop, nor where the blocks before a loop entered at its test, at
// its end, go into the test, but where a loop is in another, or follows
// one.
//
// The searches are Tarjan's, over predecessors -- the reverse graph has the
// same components -- where an edge's being a back edge is known, and from
// the headers alone: a component with a header in it is found whole from
// it, and a block that reaches no header is of no loop's body. The whole
// graph's is made from the headers whose components an edge asks about, and
// leaves out the blocks the first search came to and found no header
// reaches: of a component with a block a header reaches, a header reaches
// every block.
func (c *core) innerLoops() loopSearch {
	f := c.f
	var n loopSearch
	if c.ws != nil {
		n.stack, n.path, n.members = c.ws.budgetStack[:0], c.ws.budgetPath[:0], c.ws.budgetBody[:0]
		n.comps, n.outs = c.ws.budgetComps[:0], c.ws.budgetOuts[:0]
	}
	for n.first < len(f.Blocks) && !f.Blocks[n.first].LoopHeader {
		n.first++
	}
	if n.first == len(f.Blocks) {
		return n
	}
	nb := numBlocks(f)
	n.star = c.ints(nb)
	for _, h := range f.Blocks[n.first:] {
		if h.LoopHeader {
			n.search(c, n.star, h, true)
		}
	}
	var whole []int
	c.steps += len(n.outs)
	for _, e := range n.outs {
		k := foundComp(n.star[e.to.ID])
		if k < 0 {
			continue
		}
		comp := &n.comps[k]
		if comp.header < 0 || comp.open {
			continue
		}
		h := n.members[comp.header]
		if e.to == h && !h.Backedge[e.i] {
			continue
		}
		if whole == nil {
			whole = c.ints(nb)
		}
		n.search(c, whole, h, false)
		if whole[e.to.Preds[e.i].ID] == whole[h.ID] {
			comp.open = true
		}
	}
	return n
}

// search finds the components of the blocks that reach r, over
// predecessors, in the table t (found): in the star graph, which has no
// edges into a header that are not back edges, where star is set, listing
// the components with a header in them and noting the edges into a
// component from one behind (outs); in the function's graph otherwise,
// without the blocks the star search found not behind, only numbering
// them. It takes a step for each predecessor it looks at but a header's
// ways in in the star graph.
func (n *loopSearch) search(c *core, t []int, r *ssa.Block, star bool) {
	if t[r.ID] != 0 {
		return
	}
	n.count++
	t[r.ID] = n.count
	n.path = append(n.path, loopFrame{b: r, root: true, behind: star && r.LoopHeader})
	for len(n.path) > 0 {
		top := &n.path[len(n.path)-1]
		b := top.b
		if i := int(top.i); i < len(b.Preds) {
			top.i++
			// A header's way in, other than by a back edge, the star
			// search looks at as a loop's walk looked at its own: no
			// step.
			if star && b.LoopHeader && !b.Backedge[i] {
				continue
			}
			c.steps++
			p := b.Preds[i]
			if !star && foundAhead(n.star[p.ID]) {
				continue
			}
			switch x := t[p.ID]; {
			case x == 0:
				n.count++
				t[p.ID] = n.count
				n.path = append(n.path, loopFrame{b: p, root: true, behind: star && p.LoopHeader})
			case x > 0: // not in a component yet: in b's
				if x < t[b.ID] {
					t[b.ID], top.root = x, false
				}
			case star && foundBehind(x):
				top.behind = true
				n.outs = append(n.outs, loopEdge{b, i})
			}
			continue
		}
		fr := *top
		n.path = n.path[:len(n.path)-1]
		var up *loopFrame
		if k := len(n.path); k > 0 {
			up = &n.path[k-1]
		}
		if !fr.root {
			// b's component is that of a block the path came through,
			// which is up's.
			n.stack = append(n.stack, b)
			if t[b.ID] < t[up.b.ID] {
				t[up.b.ID], up.root = t[b.ID], false
			}
			up.behind = up.behind || fr.behind
			continue
		}
		// b's component: b, and the blocks left after it not yet in a
		// component, whose numbers are b's or after.
		low := t[b.ID]
		j := len(n.stack)
		for j > 0 && t[n.stack[j-1].ID] >= low {
			j--
		}
		rest := n.stack[j:]
		n.stack = n.stack[:j]
		var x int
		if !star {
			n.ncomp++
			x = -1 - n.ncomp
		} else {
			// The component is b and rest; h is where its header is in it,
			// and hs how many it has.
			h, hs := 0, 0
			if b.LoopHeader {
				hs = 1
			}
			for i, m := range rest {
				if m.LoopHeader {
					h, hs = i+1, hs+1
				}
			}
			if hs == 0 {
				x = found(-1, fr.behind)
			} else {
				start := len(n.members)
				n.members = append(append(n.members, b), rest...)
				header := int32(start + h)
				if hs > 1 {
					header = -1
				}
				n.comps = append(n.comps, loopComp{start: int32(start), header: header})
				x = found(len(n.comps)-1, true)
			}
		}
		t[b.ID] = x
		for _, m := range rest {
			t[m.ID] = x
		}
		if up != nil && star && foundBehind(x) {
			up.behind = true
			n.outs = append(n.outs, loopEdge{up.b, int(up.i) - 1})
		}
	}
}

// counterChain is how long, in cycles, a loop's turn waits on a budget
// counted in memory: the counter's load, its decrement and its store,
// forwarded to the next turn's load -- microbench's loop_sum, its turn an
// addition, ran 1.3 to 1.7 ns a turn counting so.
const counterChain = 6

// turnChain is how long a turn of the loop of header h, its blocks in
// body, those whose entry in the table in is mark, waits on itself: of
// each header phi, the latency (latency) of the longest path through the
// loop's values from the phi to its value on a back edge. A loop whose chain is as long as the counter's own
// (counterChain) or longer hides the counter in memory, and a register
// would save it nothing a turn, while each entry paid the register's load
// and each exit its store: AWFY's List, 1.5 to 2.9% slower with the
// budget in a register, whose isShorterThan walks two lists of a few
// nodes a call (x = x.next: an object's check, its shape's, its field's
// cell, the field, each a load the next waits on).
func (c *core) turnChain(h *ssa.Block, body []*ssa.Block, in []int, mark int, t *chainTables) int {
	nv := c.f.NumValues()
	if len(t.seen) < nv {
		// Made, or grown, where a function has more values than any
		// before it; stamps (phi) go on from compile to compile.
		t.memo, t.seen, t.phi = make([]int32, nv), make([]int32, nv), 0
	}
	t.in, t.mark, t.h = in, mark, h
	defer func(was int) { c.steps += t.visits - was }(t.visits)
	// Each header phi's paths walk the values of the body that reach its
	// value on a back edge once (path's memo), counted as the compile's
	// steps; the walk stops at the first phi whose chain is the counter's
	// or longer, whose answer the others cannot change.
	chain := 0
	for _, p := range h.Values {
		if p.Op != ssa.OpPhi {
			break
		}
		if t.phi == math.MaxInt32 {
			clear(t.seen)
			t.phi = 0
		}
		t.phi++
		for i, a := range p.Args {
			if h.Backedge[i] && in[h.Preds[i].ID] == mark {
				chain = max(chain, t.path(a, p, nv))
			}
		}
		if chain >= counterChain {
			break
		}
	}
	return chain
}

// turnOrder orders the body of the loop of header h -- the blocks whose
// entry in the table in is mark -- for everyTurn: a depth-first search's
// reverse postorder from h, the back edges left out, and, at each place,
// how many of the body's edges pass over it, from a block before it to
// one after it, a back edge going past the last. One search of the body
// and one pass over its edges, made at the loop's first call of Go.
func (c *core) turnOrder(h *ssa.Block, in []int, mark int, t *chainTables) {
	if nb := numBlocks(c.f); len(t.pos) < nb {
		t.pos, t.visit, t.stamp = make([]int32, nb), make([]int32, nb), 0
	}
	if t.stamp == math.MaxInt32 {
		clear(t.visit)
		t.stamp = 0
	}
	t.stamp++
	t.post = t.post[:0]
	t.dfs = append(t.dfs[:0], turnFrame{b: h})
	t.visit[h.ID] = t.stamp
	for len(t.dfs) > 0 {
		fr := &t.dfs[len(t.dfs)-1]
		if fr.i < len(fr.b.Succs) {
			s := fr.b.Succs[fr.i]
			fr.i++
			c.steps++
			if s != h && in[s.ID] == mark && t.visit[s.ID] != t.stamp {
				t.visit[s.ID] = t.stamp
				t.dfs = append(t.dfs, turnFrame{b: s})
			}
			continue
		}
		t.post = append(t.post, fr.b)
		t.dfs = t.dfs[:len(t.dfs)-1]
	}
	n := int32(len(t.post))
	for i, b := range t.post {
		t.pos[b.ID] = n - 1 - int32(i)
	}
	t.cross = slices.Grow(t.cross[:0], int(n)+1)[:n+1]
	clear(t.cross)
	for _, u := range t.post {
		a := t.pos[u.ID]
		for _, s := range u.Succs {
			z := n // a back edge, past the last
			if s != h {
				if in[s.ID] != mark {
					continue // out of the loop: no turn
				}
				z = t.pos[s.ID]
			}
			if z > a+1 {
				t.cross[a+1]++
				t.cross[z]--
			}
		}
	}
	for i := int32(1); i < n; i++ {
		t.cross[i] += t.cross[i-1]
	}
}

// everyTurn reports whether block b of the loop turnOrder ordered last
// runs on every turn: is on every path from its header to one of its back
// edges. A block no edge of the body passes over is: a path through such
// an edge, before the block in order and after it, would miss it.
func (t *chainTables) everyTurn(b *ssa.Block) bool { return t.cross[t.pos[b.ID]] == 0 }

// turnFrame is a block of turnOrder's search and its next successor.
type turnFrame struct {
	b *ssa.Block
	i int
}

// path is the longest path, in cycles, from the header phi p to v through
// the loop being looked at (turnChain), or -1 where none reaches it; nv is
// the function's values' count.
func (t *chainTables) path(v, p *ssa.Value, nv int) int {
	if v == p {
		return 0
	}
	if b := v.Block; v.ID >= nv || b == nil || t.in[b.ID] != t.mark || b == t.h && v.Op == ssa.OpPhi {
		return -1 // outside the loop, or another header phi
	}
	if t.seen[v.ID] == t.phi {
		return max(int(t.memo[v.ID]), -1)
	}
	t.visits++
	t.seen[v.ID], t.memo[v.ID] = t.phi, -2
	d := -1
	for _, a := range v.Args {
		d = max(d, t.path(a, p, nv))
	}
	if d >= 0 && v.Op != ssa.OpPhi {
		d += latency(v.Op)
	}
	t.memo[v.ID] = int32(d)
	return d
}

// chainTables are turnChain's state. By value ID: memo, the longest path
// to the value from the phi being looked at, -1 where none reaches it, -2
// while it is being found (a cycle through a phi of a block in the loop);
// seen, the phi (a stamp, phi) memo holds it for. They are made at the
// first loop that may count its budget in a register and kept in the
// workspace, grown with the functions and never cleared, the stamps going
// on from compile to compile. The loop's blocks are those whose entry in
// in is mark, h its header; visits counts path's walks of a value.
// turnOrder's are kept so too: by block ID, pos, a block's place in the
// order, and visit, the search (stamp) that met it; its search's stack,
// the blocks in postorder, and the edges over each place.
type chainTables struct {
	memo, seen []int32
	in         []int
	mark       int
	h          *ssa.Block
	phi        int32
	visits     int
	pos, visit []int32
	stamp      int32
	dfs        []turnFrame
	post       []*ssa.Block
	cross      []int32
}

// latency is how many cycles an operation's result takes from its
// operands', as amd64's code computes it: a load's four, a floating-point
// addition's three, an integer operation's one; a call of Go's a hundred.
func latency(op ssa.Op) int {
	switch op {
	case ssa.OpObjectOf, ssa.OpArrayOf, ssa.OpIndexedOf, ssa.OpElemRead, ssa.OpBigElemRead, ssa.OpElemCell,
		ssa.OpLength, ssa.OpPropRead, ssa.OpPropCell, ssa.OpLoadCell, ssa.OpStringProp,
		ssa.OpStringCode, ssa.OpStringChar, ssa.OpCodeChar, ssa.OpCodeCharOr, ssa.OpTypeofCell, ssa.OpSubstringChar, ssa.OpStringCodePointOr, ssa.OpStringAtOr, ssa.OpCursorCell,
		ssa.OpUpvalueCell, ssa.OpLocalCell, ssa.OpGlobalCell, ssa.OpLexCell, ssa.OpBindingCell, ssa.OpHolderCell, ssa.OpNewTarget:
		return 4
	case ssa.OpAddF64, ssa.OpSubF64, ssa.OpMulF64, ssa.OpMaxF64, ssa.OpMinF64, ssa.OpSignF64,
		ssa.OpMulI32, ssa.OpMulI64, ssa.OpMulW, ssa.OpMulU64:
		return 3
	case ssa.OpToInt32, ssa.OpI32ToF64, ssa.OpU32ToF64, ssa.OpFroundF64, ssa.OpBigOfF64:
		return 4
	case ssa.OpFloorF64, ssa.OpCeilF64, ssa.OpTruncF64, ssa.OpRoundF64:
		return 6
	case ssa.OpDivF64:
		return 13
	case ssa.OpSqrtF64:
		return 20
	case ssa.OpDivI64, ssa.OpModI64, ssa.OpDivU64, ssa.OpModU64:
		return 40
	case ssa.OpModF64, ssa.OpPowF64, ssa.OpPowI64, ssa.OpMathCall, ssa.OpStringMethod,
		ssa.OpInstanceOf, ssa.OpBigBox:
		return 100
	}
	return 1
}

// resultDropped reports a call whose result nothing uses: its return
// stores it nowhere, neither in its keep cell nor in a register, and so
// tests no write-barrier flag.
func (c *core) resultDropped(v *ssa.Value) bool { return v.ID < len(c.dropped) && c.dropped[v.ID] }

// saved is a register a call saves, and the spill slot it saves it in; or,
// if frame is not 0, the frame's slot frame-1 it reads it back from, which
// holds its word throughout the call (frameResident), with nothing saved.
//
// id is the value saved, by ID: a register the call saves holds that
// value, and no other the code may also have kept there before or after
// it (callWord).
//
// cold marks, at a call of Go, a value only the call's refusal reads after
// it: saved for that, restored only on its way (mir's goCallingLive and
// goLive), not on the way the code goes on after the call.
type saved struct {
	reg, slot int
	float     bool
	wide      bool // raw 64-bit Int64/Uint64 split across [slot, slot+1]
	rawRef    bool // raw 32-bit engine-heap Ref saved in slot
	tagged    bool // tagged 64-bit engine-heap Value saved in slot
	frame     int
	id        int
	cold      bool
}

// isWideInt reports whether v holds a raw 64-bit integer (unboxed BigInt)
// whose arbitrary 64-bit bit pattern could decode as an engine-heap Ref if
// stored raw in a single ValueStack slot; spilled/saved wide ints therefore
// occupy two consecutive zero-extended 32-bit half slots.
func isWideInt(v *ssa.Value) bool {
	return v != nil && (v.Type == ssa.Int64 || v.Type == ssa.Uint64)
}

// openSave is a live-in-register interval tracked across calls in PhaseSaves,
// stored as a pointer-free value struct so compaction incurs no write barriers.
type openSave struct {
	end   int32
	id    int32
	frame int32 // >= 0 if candidate frameResident slot, else -1
	reg   int16
	flags uint16 // bit 0: float, bit 1: OpPhi, bit 2: wide 64-bit int
}

// frameResidentSlot returns the frame slot o if x is a frame-resident load
// candidate (a local or receiver loaded at entry from a slot no closure
// assigns), or -1 otherwise.
func (c *core) frameResidentSlot(x *ssa.Value) int32 {
	y := x
	if x.Op == ssa.OpUnboxF64 {
		y = x.Args[0]
	}
	if y.Op != ssa.OpLoadSlot {
		return -1
	}
	o := y.Aux
	if o >= 0 && (o < c.f.FrameLocals && !c.f.Assigned(o) || o == c.f.ThisSlot) {
		return int32(o)
	}
	return -1
}

// frameSaves reports whether v, a call that saves the registers live
// across it, leaves in a register what the frame holds throughout
// (frameResidentSlot), to be read back from the frame's slot after it
// rather than saved: a native call of a function with no generator's
// frame and no super's, whose state the frame is.
func frameSaves(v *ssa.Value) bool {
	sites := v.Calls()
	if v.Op != ssa.OpCall || len(sites) == 0 || sites[0].Go != 0 || len(sites[0].Gens) != 0 || v.State == nil {
		return false
	}
	for _, t := range sites {
		if t.Super {
			return false
		}
	}
	return true
}

// callSaves are the calls that save the registers live across them
// (savesOf), what they cost an interval in a register (across).
type callSaves struct {
	// pos are the calls' positions, in order, and run, by each, how
	// often those up to it run, summed (as allocate's run); frame is run
	// of the calls alone that read back what the frame holds rather than
	// save it (frameSaves).
	pos        []int32
	run, frame []uint64
	// next is across's first call past the last interval's start.
	next int
	c    *core
}

// callSavesOf finds the calls of kv, the values the saves look at, at
// their positions (pos), each weighed as its block (run).
func (c *core) callSavesOf(kv []*ssa.Value, pos []int, run []uint64) callSaves {
	s := callSaves{c: c}
	n := 0
	for _, v := range kv {
		if savingCall(v) || goesLive(v) {
			n++
		}
	}
	if n == 0 {
		return s
	}
	s.pos, s.run, s.frame = c.int32s(n)[:0], c.words(n)[:0], c.words(n)[:0]
	var sum, fsum uint64
	var turns everyTurn
	for _, v := range kv {
		if savingCall(v) || goesLive(v) {
			p := pos[v.ID]
			w := run[p+1] - run[p]
			if w > 1 && !turns.runs(c, v.Block) {
				// A call some turns of its loop make and others not -- a
				// cache's miss, Go's read of what the megamorphic cache did
				// not have -- is not counted: how often it runs is not
				// known, and counted at its loops' weight it had outweighed
				// the values every turn reads, which went to their slots
				// and were loaded at each use (mega_late).
				w = 0
			}
			sum += w
			if frameSaves(v) {
				fsum += w
			}
			s.pos, s.run, s.frame = append(s.pos, int32(p)), append(s.run, sum), append(s.frame, fsum)
		}
	}
	return s
}

// domOrder shares the walk between call-save costs and spill classes.
func (c *core) domOrder() ([]int, []int) {
	if c.domPre == nil {
		c.domPre, c.domPost = c.f.DomOrder()
	}
	return c.domPre, c.domPost
}

// everyTurn tells the blocks that run on every turn of the innermost loop
// holding them: each dominates every latch of that loop -- a block of the
// loop that goes to its entry -- so that no turn goes round without
// passing it. A loop inside another is weighed as running on each of the
// outer's turns, as the allocation weighs every block it holds (run);
// whether it runs at all on one is that weighing's, not the call's. Found
// where callSavesOf first asks, of the function's dominator tree
// (ssa.Func's DomOrder) and its loops (loopMasks).
//
// A loop's entry is its header where the header dominates the loop's
// blocks, and its latches the sources of its back edges. The builder
// marks a loop's header by the register code's PCs (ssa's
// markBackedges), the first block of its body, which need not dominate
// the loop: a loop entered at a test laid after its body -- a condition
// the step-and-branch does not take, a body past its reach, which jumps
// back through a jump of its own -- and a loop of a compile entered in
// its middle as well as at its start (an on-stack entry at an inner
// loop, a generator's resumption) are entered elsewhere. Its entry is
// then the loop's block first in the dominator tree's walk, which
// dominates the rest, and its latches the entry's predecessors in the
// loop: taken by the marked header, no block of the body ran on every
// turn, and a loop of thousands of calls had weighed none of them
// (callSaves), its phis kept in registers saved and restored at every
// call.
type everyTurn struct {
	pre, post []int
	// headers are the loops' headers, by their bits in loopMasks.
	headers  [64]*ssa.Block
	nheaders int
	made     bool
	// entries are, by bit, the loops' entries: the header where it
	// dominates the loop, the loop's block first in the dominator tree's
	// walk where it does not, found in one walk of the blocks laid out.
	entries [64]*ssa.Block
}

// runs reports whether b runs on every turn of the innermost loop holding
// it, the one whose header the most loops hold.
func (t *everyTurn) runs(c *core, b *ssa.Block) bool {
	masks := c.loopMasks()
	if !t.made {
		t.made = true
		t.pre, t.post = c.domOrder()
		for _, h := range c.f.Blocks {
			if h.LoopHeader && t.nheaders < len(t.headers) {
				t.headers[t.nheaders] = h
				t.entries[t.nheaders] = h
				t.nheaders++
			}
		}
		c.steps += len(c.order)
		for _, x := range c.order {
			for m := masks[x.ID]; m != 0; m &= m - 1 {
				if k := bits.TrailingZeros64(m); t.pre[x.ID] < t.pre[t.entries[k].ID] {
					t.entries[k] = x
				}
			}
		}
	}
	var inner *ssa.Block
	k := 0
	for m := masks[b.ID]; m != 0; m &= m - 1 {
		if i := bits.TrailingZeros64(m); inner == nil || bits.OnesCount64(masks[t.headers[i].ID]) > bits.OnesCount64(masks[inner.ID]) {
			inner, k = t.headers[i], i
		}
	}
	if inner == nil {
		return true
	}
	if e := t.entries[k]; e != inner {
		// The loop's latches: its entry's predecessors in the loop.
		for _, p := range e.Preds {
			if masks[p.ID]&(1<<k) != 0 && !t.dominates(b, p) {
				return false
			}
		}
		return true
	}
	for i, p := range inner.Preds {
		if inner.Backedge[i] && !t.dominates(b, p) {
			return false
		}
	}
	return true
}

// dominates reports whether a dominates b.
func (t *everyTurn) dominates(a, b *ssa.Block) bool {
	return t.pre[a.ID] <= t.pre[b.ID] && t.post[b.ID] <= t.post[a.ID]
}

// across is what it costs in a register at the calls it lives across,
// each saving it before and restoring it after (savesOf): a store and a
// load, weighed as the call's block -- a load alone where the call reads
// it back from the frame, which holds it (frameResidentSlot). The scan
// meets the intervals by their starts, so next, the first call past the
// last one's start, only moves on (the scan sets it to 0 for each
// class); an interval with no call inside it, most of them, costs a
// comparison, inlined where the scan asks.
func (s *callSaves) across(it *interval) int64 {
	if s.next < len(s.pos) && int(s.pos[s.next]) < it.end {
		return s.weigh(it)
	}
	return 0
}

// weigh is across's cost of it, where a call from next on is before its
// end: next moves past the calls at or before its start first.
func (s *callSaves) weigh(it *interval) int64 {
	i := s.next
	for i < len(s.pos) && int(s.pos[i]) <= it.start {
		i++
	}
	s.next = i
	if i == len(s.pos) || int(s.pos[i]) >= it.end {
		return 0
	}
	j, _ := slices.BinarySearch(s.pos[i+1:], int32(it.end))
	j += i + 1
	w, f := s.run[j-1], s.frame[j-1]
	if i > 0 {
		w, f = w-s.run[i-1], f-s.frame[i-1]
	}
	if s.c.frameResidentSlot(it.v) < 0 {
		f = 0
	}
	return 2*int64(min(w, math.MaxInt32)) - int64(min(f, math.MaxInt32))
}

// schedule is phiSchedule's lists.
type schedule struct {
	moves []phiMove
	steps []phiStep
	// readers counts, by location (locKey), the pending moves that read
	// it; writers and reading are the first of the moves that write it and
	// read it: all 0 between edges.
	readers, writers, reading []int32
	// ahead and behind are the heaps of the moves that may be made.
	ahead, behind []int32
}

// registerFile is an architecture's allocatable general and float
// registers, and whether its arithmetic is amd64's, two-address -- an
// operation's result written over its first operand -- with three-operand
// float arithmetic only where AVX is (allocate's choices of a result's
// register among its dying operands' turn on it).
type registerFile struct {
	gprs, fprs []int
	localAMD64 bool
}

// prepare checks that f is one the backends compile, and analyses and
// allocates it, with the architecture's allocatable registers.
func prepare(w *Workspace, f *ssa.Func, enc abi.Encoding, opts Options, regs registerFile) (*core, error) {
	f.Finish()
	var c *core
	if w != nil {
		c = &w.core
		// The lists of the calls' states and of the cells are built in
		// the workspace's buffers, which finishExits copies out.
		*c = core{f: f, enc: enc, opts: opts, registerFile: regs, ws: w, sched: &w.sched, cs: &w.calls,
			goCalls: w.goCallsBuf[:0], calls: w.callsBuf[:0], cells: w.cellsBuf[:0], told: w.toldBuf[:0]}
		c.cs.frameCalls = c.cs.frameCalls[:0]
		c.cs.records = c.cs.records[:0]
		c.cs.out = c.cs.out[:0]
		c.cs.ranges = c.cs.ranges[:0]
		c.cs.goArgs = c.cs.goArgs[:0]
		c.cs.callees = c.cs.callees[:0]
		c.cs.maps.release()
	} else {
		c = &core{f: f, enc: enc, opts: opts, registerFile: regs, cs: new(callScratch)}
		c.sched = &c.own
	}
	for i := range c.header {
		// Laid once the keep cells are (layHeader).
		c.header[i] = -1
	}
	if enc.ValueSize != 8 {
		// Engine-heap slots and elements are 8-byte NaN-boxed words (shift by 3).
		return nil, fmt.Errorf("%w: %d-byte values", ErrUnsupported, enc.ValueSize)
	}
	if enc.StoreRef == 0 {
		// While Go's collector marks, every pointer of Go's the code
		// stores in Go's memory goes through Go's write barrier there.
		return nil, fmt.Errorf("%w: no StoreRef", ErrUnsupported)
	}
	if n := f.Locals + f.StackSize; n > abi.MaxSlot {
		return nil, fmt.Errorf("%w: %d slots", ErrUnsupported, n)
	}
	if f.FrameLocals < 0 || f.FrameLocals > f.Locals {
		return nil, fmt.Errorf("%w: %d frame locals of %d", ErrUnsupported, f.FrameLocals, f.Locals)
	}
	if f.ThisSlot != -1 && (f.ThisSlot < f.FrameLocals || f.ThisSlot >= f.Locals) {
		return nil, fmt.Errorf("%w: the receiver at slot %d", ErrUnsupported, f.ThisSlot)
	}
	if err := capturedUnchanged(f); err != nil {
		return nil, err
	}
	if f.Unsafe != "" {
		return nil, fmt.Errorf("%w: %s", ErrUnsupported, f.Unsafe)
	}
	c.origin = ssa.Origins(f)
	c.layout()
	if err := c.findLazy(); err != nil {
		return nil, err
	}
	c.findBudgets()
	c.lap(PhasePrepare)
	if err := c.allocate(); err != nil {
		return nil, err
	}
	c.lap(PhaseSaves)
	return c, nil
}

// entryPointer reports a guard whose successful result is the reference
// word of a frame slot that holds its entry value throughout execution.
func (c *core) entryPointer(v *ssa.Value) bool {
	if !pointerGuard(v.Op) || v.Op == ssa.OpObjectOf && v.Index == ssa.ObjectOfTry || c.f.GenEntry {
		return false
	}
	x := v.Args[0]
	if x.Op != ssa.OpLoadSlot || x.Type != ssa.Tagged || x.Shadow != nil || x.Aux < 0 || x.Aux >= c.f.FrameLocals {
		return false
	}
	if x.Aux >= 2 && x.Aux < c.f.Params && !c.f.ParamsHome {
		return false
	}
	o, known := c.origin.Of(x)
	return known && o == x.Aux && c.entrySlot(o)
}

// unread reports whether no code and no state reads v: a guard made for its
// check alone.
func (c *core) unread(v *ssa.Value) bool {
	it := &c.ivs[v.ID]
	return it.v == v && it.end == it.start
}

func pointerGuard(op ssa.Op) bool {
	return op == ssa.OpObjectOf || op == ssa.OpArrayOf || op == ssa.OpIndexedOf
}

// skipValue reports a definition that emits no instructions. A pointer
// rematerialized from its input's home still has its guard at definition.
func (c *core) skipValue(v *ssa.Value) bool {
	return v.Op == ssa.OpPhi || c.knownObject(v) || c.isLazy(v) && !pointerGuard(v.Op) && v.Op != ssa.OpPropCell && v.Op != ssa.OpElemCell && v.Op != ssa.OpStringProp
}

// homeSpills reads each spilled entry's load of a parameter from its slot
// where it is used, as findLazy's loads that only frame states name are
// (materialize), rather than store it to its spill slot at the entry and
// load it from there: in code whose parameters' slots hold their values
// throughout (ssa.Func's ParamsHome), a load no frame state names at
// another slot (otherSlot) -- an exit leaves its slot as it is -- and no
// phi takes or is, spilled whole, not split. V8's register allocator gives
// a parameter's live range its incoming stack slot as its spill operand
// (ConstraintBuilder), so that spilling it stores nothing. Each such
// parameter had been a store at every entry: Octane's compiles spill
// 1,634 of them. A constant cell spilled whole has its address in the code.
//
// A ToInt32 spilled whole is made lazy too, computed from its double at
// each use, where the double is in its register throughout the ToInt32's
// interval: a use of the ToInt32 is no use of the double, so the double's
// liveness says nothing of it, and only stretches of the double's own
// liveness that hold each of the ToInt32's live ranges keep the register
// the double's and saved at every call there (a value in a live-range
// hole is neither: inHoleAt). pos is each value's position, as allocate
// numbers them.
func (c *core) homeSpills(spillHomes []*ssa.Value, iv []interval, pos []int) {
	for _, v := range spillHomes {
		if v.Op == ssa.OpLoadSlot && c.useFlags[v.ID]&otherSlot != 0 {
			continue
		}
		if l, ok := c.loc(v); !ok || l.reg >= 0 || l.spill < 0 {
			continue
		}
		if _, _, split := c.split(v); split {
			continue
		}
		if v.Op == ssa.OpToInt32 {
			// The same double must still be in its register at every
			// use. A call can restore a value only on its exit path.
			x := v.Args[0]
			xl := c.locs[x.ID]
			src, dst := iv[x.ID], iv[v.ID]
			// A save at the double's final instruction or its predecessor
			// may be cold (savesOf). Earlier calls restore it on success.
			if !c.hasLoc[x.ID] || xl.reg < 0 || xl.spill >= 0 || src.start > dst.start || src.end <= dst.end+1 {
				continue
			}
			if rs := c.scanSt.rangesOf(x.ID); rs != nil && !c.heldThroughout(rs, v, dst) {
				// The double has a hole where the ToInt32 is live: its
				// register may be another value's there, and a call there
				// does not save it.
				continue
			}
			if c.opts.CheckAllocations {
				c.checkLazyInt32(v, x, iv, pos)
			}
		}
		c.lazy[v.ID] = true
	}
}

// heldThroughout reports whether rs, a value's live ranges, hold each of
// v's, interval it, the last to past its end.
func (c *core) heldThroughout(rs []liveRange, v *ssa.Value, it interval) bool {
	vr := c.scanSt.rangesOf(v.ID)
	var one [1]liveRange
	if vr == nil {
		one[0] = liveRange{int32(it.start), int32(it.end)}
		vr = one[:]
	}
	for i, r := range vr {
		to := int(r.to)
		if i == len(vr)-1 {
			to += 2
		}
		if !rangesHold(rs, int(r.from), to) {
			return false
		}
	}
	return true
}

// checkLazyInt32 checks, for checkAllocation, a ToInt32 v homeSpills makes
// lazy from its double x: that no other value is given x's register while
// v is live, and that every call within v's interval, past which v is
// still read, saves x's register and restores it on its way on, not only
// on its exit's (saved's cold).
func (c *core) checkLazyInt32(v, x *ssa.Value, iv []interval, pos []int) {
	fail := func(format string, args ...any) {
		panic(&AllocationError{fmt.Sprintf("%v, lazy from %v: ", v, x) + fmt.Sprintf(format, args...)})
	}
	xl, dst := c.locs[x.ID], iv[v.ID]
	span := c.scanSt.rangesOf(v.ID)
	if span == nil {
		span = []liveRange{{int32(dst.start), int32(dst.end)}}
	}
	for id := range iv {
		w := iv[id].v
		if w == nil || w == x || w == v || id >= c.f.NumValues() || !isFloat(w) {
			continue
		}
		if _, _, split := c.split(w); split {
			continue
		}
		l, ok := c.loc(w)
		if !ok || l.reg != xl.reg {
			continue
		}
		wr := c.scanSt.rangesOf(id)
		var one [1]liveRange
		if wr == nil {
			one[0] = liveRange{int32(iv[id].start), int32(iv[id].end)}
			wr = one[:]
		}
		if rangesOverlap(wr, span) {
			fail("%v holds the double's register x%d at once", w, xl.reg)
		}
	}
	for _, s := range c.savers {
		p, within := int32(pos[s.ID]), false
		for _, r := range span {
			within = within || r.from < p && p < r.to
		}
		if !within {
			continue
		}
		found := false
		for _, sv := range c.savesOf(s) {
			if sv.float && sv.reg == xl.reg && !sv.cold {
				found = true
			}
		}
		if !found {
			fail("%v within its interval does not save x%d", s, xl.reg)
		}
	}
}

// ErrUnsupported reports a function the backend does not compile yet.
var ErrUnsupported = errors.New("mir: unsupported")

// ErrNoCallEntry reports a native call whose callee may have no call entry
// at run time -- its link's entry 0, one not compiled yet or that native
// callers no longer call -- where the call may not call Go (ssa.CallSite's
// Window, abi.Encoding's CallGo): code has no way to go on past such a
// callee, and the function is not compiled. Register code's calls may
// call Go, and no compile meets it; a compile refused for it is counted
// (in the VM's -jitreport) and a panic in the VM's tests.
var ErrNoCallEntry = errors.New("mir: a native call whose callee may have no call entry, which may not call Go")

// BrokenSite is what amd64 code notes of a call it went on past, broken
// (Code's Broken): of a call of Go, its description st's operation and the
// low 16 bits of its PC, and of a native call, st nil, no operation.
func BrokenSite(st *abi.GoCallState) uint32 {
	if st == nil {
		return 1 << 30
	}
	return 1<<30 | uint32(st.Op&0xff) | st.PC&0xffff<<8
}

// Code is a compiled function: its bytes, and the offset of the entry for
// each slot IR PC that has one.
type Code struct {
	Bytes   []byte
	Entries map[int]int
	// C2Loops counts the loops whose back edges poll by their induction
	// variable (c2Loop), RegBudgets those that count their budget in a
	// register (budget), and C2Refused the C2 loops the compile emitted
	// again polling in memory, which a way in or out of their code did not
	// keep the count of (c2Check).
	C2Loops, RegBudgets, C2Refused int
	// CallEntry is the offset of the code's call entry, where native
	// callers jump (abi.Context's ReturnTo says how), or -1 for none: the
	// frame and the context the function runs in made once, here, not at
	// every call. Resume is the offset of the routine Go goes on after a
	// native call through (jit's SSACode.Resume), or -1 for code that makes
	// none. Lazy is the offset of the routine a native call of the code
	// returns to once the code is invalid (abi.ExitLazy, jit's
	// SSACode.LazyExit), or -1 for code that makes none.
	CallEntry, Resume, Lazy int
	// GenEntry is the offset of the entry a loop's step that resumes a
	// generator of the function natively jumps to (ssa.Func's GenEntry),
	// or -1 for none.
	GenEntry int
	// NoElements says the code takes the realm's Array.prototype and
	// Object.prototype (ssa.Func's ArrayProtos, a CallSite's Protos) to
	// hold no element, no index in their tables and the first the
	// second's prototype, without checking them: a push, an append, a
	// store into a hole and the in operator's answer of an index. It
	// depends on the realm's no-elements protector, which Go breaks where
	// either is given one, as V8's code depends on its
	// NoElementsProtector; the install lists the code on it.
	NoElements bool
	// Cells are the validity cells of the prototype chains the code takes
	// as they were compiled, their layouts not compared (ssa.Holder's
	// Cell): the code depends on each, which the VM invalidates before
	// any object on its chain changes its layout or its prototype; the
	// install lists the code on each, or refuses it where one is invalid.
	Cells []uintptr
	// Bindings are the VM's cells of the constant global bindings the code
	// took the values of (ssa.Func's Bindings): it depends on each, and
	// keeps it, reading a value in one.
	Bindings []unsafe.Pointer
	// Inside are the shapes the code takes every object of to have its
	// values in its own allocation (ssa.Func's Inside): the code depends
	// on each, which the VM breaks as it gives an object of the shape a
	// table of its own; the install lists the code on each, or refuses it
	// where that has happened. InsideCases counts, of the shapes' cases of
	// its operations on an object's own properties, those made so, and
	// those that load where the values are.
	Inside      []uintptr
	InsideCases [2]int32
	// Broken, of a compile with Options' CheckBroken, is what the code
	// asks: the VM sets the first as a dependency of the code breaks, and
	// the code, where it goes on after a call since, writes the second:
	// what BrokenSite says of the first such call, or, on arm64, a word
	// that is not 0.
	Broken *[2]uint32
	// TailEntry is the offset of the entry another function's call in
	// tail position jumps to (ssa.Func's TailEntry), or -1 for none: a
	// routine that makes what the call entry makes past the frame's window,
	// of the frame's size -- its operands' address, the VM's stack's top
	// and high water -- and its bindings past its parameters undefined, as
	// the call entry does, then goes on at the start.
	TailEntry int
	// Text is how many of Bytes are instructions: past them are the code's
	// own constants (amd64's movImm), data.
	Text int
	// Calls are the descriptions of its native calls' states, which the
	// calls name by address (abi.Context's CallState), as Exits.
	Calls []*abi.CallState
	// Frame is the frame's layout (abi.ExitFrame), which the code's calls'
	// and exits' descriptions share: where Go finds the level's header
	// words (abi.Context's HeaderAt).
	Frame *abi.ExitFrame
	// Spills counts the spill slots the code uses, the frame's from
	// SpillBase on (spillDisp).
	Spills int
	// Snapshot is how many slots past the frame's end its calls of Go
	// that save every register take while Go runs (savingCall's snapshot
	// and its link), 0 for code that makes none: room the VM keeps below
	// every context's StackEnd, as for the frame.
	Snapshot int
	// FramePast is how many slots the code's frame takes past its operands'
	// first (the context's Stack): its operands, loops' slots, homes and
	// inlined frames, its header, and the two slots its native calls'
	// frame records lie in (pastStack). A native callee's window starts
	// past them: where Go puts the VM's stack's top as it enters the code.
	FramePast int
	// EntryHomes are the homes the entries Go makes read, by PC (abi's
	// EntryHome), which Go copies from the window before it enters there
	// (entryHomes): nil where the code keeps no register in a home.
	EntryHomes []abi.EntryHome
	// GoCalls are the descriptions of its calls of Go, which the calls name
	// by address (abi.Context's GoState).
	GoCalls []*abi.GoCallState
	// Exits are the descriptions the code's exits name by address
	// (abi.ExitDescriptor), which whoever holds the code keeps alive.
	Exits []*abi.ExitDescriptor
	// Marks say what each stretch of Bytes was emitted for, in the order
	// of their offsets, and Listing is the SSA compiled: both only while
	// Annotate is set, for a profiler of native code.
	Marks   []Mark
	Listing string
	// Filled is how far the code's jumps go, where it has filling (Options'
	// Fill).
	Filled *Filled
	// core is the compiler's state, for Locations.
	core *core
}

// SpillBase is where the code's spill slots begin, in slots past its
// frame's operands' first (spillDisp).
func (c *Code) SpillBase() int { return c.core.spillBase() }

// KeepBase is where the code's keep cells begin, in slots past its
// frame's operands' first (keepDisp).
func (c *Code) KeepBase() int { return c.core.keepBase() }

// Encoding is the value encoding the code was compiled for.
func (c *Code) Encoding() *abi.Encoding { return &c.core.enc }

// Data are the offsets, in ascending order, of the words among the code's
// instructions that are data, abi.CallMarkerSize bytes each: the call
// markers (abi.CallMarker) laid just before each native call's
// continuation and lazy prefix (abi.CallState's Cont, Lazy), after an
// unconditional jump and never run, and before a linked marker
// (abi.CallMarkerLinked) the address of its call's description. What
// disassembles the code steps over them, and what compares two builds'
// code compares them apart from it: a marker's code id is the runtime's,
// a description's address the process's.
func (c *Code) Data() []int {
	out := make([]int, 0, 2*len(c.Calls))
	for _, st := range c.Calls {
		if st.Cont != 0 {
			at := int(st.Cont) - abi.CallMarkerSize
			out = append(out, at)
			if at >= abi.CallLinkSize && at+abi.CallMarkerSize <= len(c.Bytes) && abi.CallMarkerHasLink(binary.LittleEndian.Uint64(c.Bytes[at:])) {
				out = append(out, at-abi.CallLinkSize)
			}
		}
		if st.Lazy != 0 {
			out = append(out, int(st.Lazy)-abi.CallMarkerSize)
		}
	}
	slices.Sort(out)
	return out
}

// Self is the VM's id of the code (ssa.Func's Self), which the code stores
// as an immediate where it names itself to Go (abi.Context's Code, and its
// kept form, abi.CodeKept): a number the runtime gives codes as they come
// and go, for a tool that compares two runs' code to tell from the rest.
func (c *Code) Self() uint64 { return uint64(c.core.f.Self) }

// Locations lists where each value lives, for tests and debugging: made on
// demand, since compiling at run time never asks.
func (c *Code) Locations() string { return c.core.describe() }

// Spilled counts the values the allocation put in spill slots, for
// measuring the code: a value lazy or in a register is none.
func (c *Code) Spilled() int {
	n := 0
	k := c.core
	for _, b := range k.order {
		for _, v := range b.Values {
			if l, ok := k.loc(v); ok && !k.isLazy(v) && l.reg < 0 {
				n++
			} else if _, _, split := k.split(v); split {
				n++
			}
		}
	}
	return n
}

// LoopSlotAccesses lists, for tests, the spill slot accesses the code
// makes in its loops: a value made in a loop's block that lives in a slot,
// or is stored to one as it is made (split); an operand or a branch's
// control read from a slot there; and a phi's move on an edge in its
// loop that reads or writes a slot, which a phi and its argument sharing
// one make none of. Frame states, which exits read, are not accesses. A
// web its loop carries unread, its members in one slot, makes none.
func (c *Code) LoopSlotAccesses() []string {
	k := c.core
	masks := k.loopMasks()
	var out []string
	inSlot := func(v *ssa.Value) (loc, bool) {
		l, ok := k.loc(v)
		return l, ok && !k.isLazy(v) && l.reg < 0 && l.spill >= 0
	}
	for _, b := range k.order {
		m := masks[b.ID]
		if m == 0 {
			continue
		}
		for _, v := range b.Values {
			if v.Op == ssa.OpPhi {
				lv, vs := inSlot(v)
				for i, a := range v.Args {
					if a == v || masks[b.Preds[i].ID]&m == 0 {
						continue
					}
					la, as := inSlot(a)
					if (vs || as) && !(vs && as && la.spill == lv.spill) {
						out = append(out, fmt.Sprintf("%v <- %v on b%d->b%d", v, a, b.Preds[i].ID, b.ID))
					}
				}
				continue
			}
			if _, s := inSlot(v); s {
				out = append(out, fmt.Sprintf("%v made in its slot", v))
			} else if _, _, split := k.split(v); split && !k.isLazy(v) {
				out = append(out, fmt.Sprintf("%v stored as it is made", v))
			}
			for _, a := range v.Args {
				if _, s := inSlot(a); s && !memOperand(a) {
					out = append(out, fmt.Sprintf("%v reads %v from its slot", v, a))
				}
			}
		}
		if x := b.Control; x != nil {
			if _, s := inSlot(x); s {
				out = append(out, fmt.Sprintf("b%d branches on %v from its slot", b.ID, x))
			}
		}
	}
	return out
}

// loc is where a value lives: a register of its class, or a spill slot;
// or, split (allocate's split), both: the register from its definition to
// its last use but a frame state's, and the slot, which the code stores it
// to as it is made (the emitters' block) and every frame state reads
// (exitView).
type loc struct {
	reg   int // register number, or -1
	spill int // spill slot, or -1
}

// split is the register and the slot of v if it is split (loc), and
// whether it is.
func (c *core) split(v *ssa.Value) (reg, slot int, ok bool) {
	if v.ID >= len(c.locs) || !c.hasLoc[v.ID] {
		return 0, 0, false
	}
	l := c.locs[v.ID]
	return l.reg, l.spill, l.reg >= 0 && l.spill >= 0
}

// chainDep reports whether the code takes the prototype chain whose first
// holder is h as compiled, comparing none of its layouts -- h has the
// chain's validity cell (ssa.Holder's Cell) -- and records the cell the
// code then depends on (Code's Cells).
func (c *core) chainDep(h ssa.Holder) bool {
	if h.Cell == 0 {
		return false
	}
	if !slices.Contains(c.cells, h.Cell) {
		c.cells = append(c.cells, h.Cell)
	}
	return true
}

// insideDep reports whether the code takes the objects of shape to have
// their values in their own allocation, ObjectRoom past their address, and
// loads no pointer to them (ssa.Func's Inside), and records the shape the
// code then depends on (Code's Inside).
func (c *core) insideDep(shape uintptr) bool {
	if _, ok := c.f.Inside[shape]; !ok || c.enc.ObjectRoom == 0 {
		c.insideCases[1]++
		return false
	}
	c.insideShape(shape)
	return true
}

// constShapeID returns the compile-time RecordShape ID for a pinned shape
// pointer, or 0 if MIR must load shape.recordID at runtime.
func (c *core) constShapeID(shape uintptr) uint32 {
	return c.f.ShapeID(shape)
}

// insideAdd is insideDep for an addition to an object of From's.
func (c *core) insideAdd(add *ssa.PropertyAdd) bool {
	if !add.Inside || add.Slot <= 0 || c.enc.ObjectRoom == 0 {
		c.insideCases[1]++
		return false
	}
	c.insideShape(add.From)
	return true
}

// additionAt is the i'th of the additions of v, a write, which its code
// tries in turn: its cache's own (ssa.Value's Add, nil for none), then the
// others its site met (Adds).
func additionAt(v *ssa.Value, i int) *ssa.PropertyAdd {
	if i == 0 {
		return v.Add()
	}
	return v.Adds()[i-1]
}

// additionAgain reports whether an addition of v's after the i'th is made
// to objects of the same shape: along a prototype chain that has changed
// since, which the object may be of where the i'th's is not.
func additionAgain(v *ssa.Value, i int) bool {
	from := additionAt(v, i).From
	return slices.ContainsFunc(v.Adds()[i:], func(a *ssa.PropertyAdd) bool { return a.From == from })
}

// addsUnder is, for v, a write whose site has met only objects without
// the property, the fewest properties one of them had once given it (of
// the additions the site has learned): an object of fewer is likely
// another to give it to. It is 0 for any other write: a site that has met
// objects that had the property, too, is as likely to meet them again.
func addsUnder(v *ssa.Value) int32 {
	if v.Add() == nil || v.Const.Bits != 0 || len(v.Cases()) != 0 {
		return 0
	}
	n := v.Add().Slot
	for _, a := range v.Adds() {
		n = min(n, a.Slot)
	}
	return n
}

func (c *core) insideShape(shape uintptr) {
	c.insideCases[0]++
	if !slices.Contains(c.inside, shape) {
		c.inside = append(c.inside, shape)
	}
}

// chainLast is the last holder of a chain, its first two holders and the
// rest past them, or none.
func chainLast(holders [2]ssa.Holder, more []ssa.Holder) ssa.Holder {
	if len(more) != 0 {
		return more[len(more)-1]
	}
	if holders[1].Object != 0 {
		return holders[1]
	}
	return holders[0]
}

// isLazy reports whether v has no location of its own (core.lazy).
func (c *core) isLazy(v *ssa.Value) bool { return v.ID < len(c.lazy) && c.lazy[v.ID] }

// isFused reports whether v is computed by its block's branch (core.fused).
func (c *core) isFused(v *ssa.Value) bool { return v.ID < len(c.fused) && c.fused[v.ID] }

// loc is v's location, and whether it has one: of a split value, its slot
// if exitView is set, else its register.
func (c *core) loc(v *ssa.Value) (loc, bool) {
	if v.ID >= len(c.locs) || !c.hasLoc[v.ID] {
		return loc{}, false
	}
	l := c.locs[v.ID]
	if l.reg >= 0 && l.spill >= 0 {
		if c.exitView {
			l.reg = -1
		} else {
			l.spill = -1
		}
	}
	return l, true
}

// locAt is v's location, or the zero location if it has none.
func (c *core) locAt(v *ssa.Value) loc {
	l, _ := c.loc(v)
	return l
}

func (c *core) setLoc(v *ssa.Value, l loc) {
	c.locs[v.ID], c.hasLoc[v.ID] = l, true
	if l.reg >= 0 {
		k := 0
		if isFloat(v) {
			k = 1
		}
		c.used[k] |= 1 << l.reg
	}
}

// usedRegs are those of regs, the general registers or the floating-point
// ones, the allocation gave a value, in regs' order: what the routines that
// save the registers for an exit or a call of Go save, as a register no
// value is in holds nothing either needs. Each list is made once, from the
// compile's tables.
func (c *core) usedRegs(regs []int, float bool) []int {
	k := 0
	if float {
		k = 1
	}
	if c.usedList[k] == nil {
		out := c.ints(bits.OnesCount64(c.used[k]))[:0]
		for _, r := range regs {
			if c.used[k]&(1<<r) != 0 {
				out = append(out, r)
			}
		}
		c.usedList[k] = out
	}
	return c.usedList[k]
}

// valueSet is a set of value IDs.
type valueSet []uint64

func (s valueSet) add(i int)      { s[i>>6] |= 1 << (i & 63) }
func (s valueSet) has(i int) bool { return s[i>>6]&(1<<(i&63)) != 0 }
func (s valueSet) each(f func(int)) {
	for w, word := range s {
		for word != 0 {
			f(w*64 + bits.TrailingZeros64(word))
			word &= word - 1
		}
	}
}

// budgetStub is a stub of a budget loop's exit (stubLabel).
type budgetStub struct {
	state *ssa.FrameState
	kind  uint64
	loop  int
}

type stubKey struct {
	state *ssa.FrameState
	kind  uint64
}

// capturedUnchanged requires that no instruction write a captured binding,
// or the receiver, past the frame's locals:
// every frame state then holds its value from entry there (in whatever
// representation the optimizer chose), and exits leave those slots alone.
func capturedUnchanged(f *ssa.Func) error {
	// A register program's scratch slots (ssa.Func's Scratch), written
	// inside one register instruction, are values, in no frame state.
	for i := f.FrameLocals; i < f.Locals-f.Scratch; i++ {
		if f.Written(i) {
			return fmt.Errorf("%w: captured slot %d is written", ErrUnsupported, i)
		}
	}
	return nil
}

// layout orders blocks as the function has them, in reverse post-order from
// the entries (ssa.Func.Blocks), so that a loop's body follows its header.
func (c *core) layout() {
	c.order = append(c.blockList(len(c.f.Blocks))[:0], c.f.Blocks...)
}

const (
	lazyUsed      byte = 1 << iota // by an argument, a control or a phi
	lazyByPhi                      // by a phi
	lazyElsewhere                  // anywhere but its own slot in frame states
)

// wordKnown marks the guard of an object that only the guard of which object it
// is reads (knownObject).
const wordKnown byte = 1 << 3

// methodWord marks a paired load whose chain guarantees the entire word.
const methodWord byte = 1 << 4

// otherSlot marks an entry load that cannot use its own slot as its spill.
const otherSlot byte = 1 << 5

// reusedLoad marks a cell load read by a control or more than one
// operand. It shares a bit with otherSlot, used only on entry loads.
const reusedLoad = otherSlot

// directReceiver leaves the address in scratch A for the next property guard.
const directReceiver byte = 1 << 6

// indexedTable marks a paired load whose cases all select a slot by Ref.
const indexedTable byte = 1 << 7

// selectedMethod marks a property cell whose cases each supply a
// tagged method instead of a table slot. Only ObjectOf uses directReceiver.
const selectedMethod = directReceiver

// loopObject marks the two null tests that prove a loop receiver is
// an object. knownTag marks the object guard they or a method lookup
// subsume. Neither uses otherSlot.
const loopObject = otherSlot
const knownTag = otherSlot

// On doubles alone, readIndex says that leaving the defining block
// required a successful array read at that index. wholeIndex says
// the value is integral wherever it is used.
const readIndex = methodWord
const wholeIndex = indexedTable

// afterAddition marks a write immediately following the transition
// that installed its starting layout. Only property cells use
// indexedTable.
const afterAddition = indexedTable

// readSlot marks an ElemWrite whose read already checked the slot.
const readSlot = indexedTable

// needsRef marks an ObjectOf with a use other than a receiver of
// a fixed property access. receiverAddr marks the ones arm64 can
// keep as addresses. Both bits are otherwise used on property cells.
const needsRef = indexedTable
const receiverAddr = methodWord

// findLazy marks values that need no location of their own.
//
// Count ordinary uses exactly. Each test below asks whether a particular
// set of ordinary uses accounts for all uses of its value. Any frame-state
// use rules that out, however many exits share the state or its slots.
//
// It refuses a function whose values merge two slots' references with no
// shadow to tell which (ssa.Origins), as it meets each.
func (c *core) findLazy() error {
	// flags marks each value, by ID, with how it is used. A slot loaded at
	// an entry and named only by frame states for that same slot needs no
	// register (lazyElsewhere clear): an exit leaves that slot as it is.
	f := c.f
	n := f.NumValues()
	flags := c.bytes(n)
	c.useFlags = flags
	// Uses, counted here rather than taken from ssa.Value's Uses: a fused
	// value has no location, which any other use would need (findFused).
	uses := c.int32s(n)
	seen := c.bools(f.NumSlotNodes())
	ref := func(s *ssa.FrameState) {
		if s != nil {
			if root, height := s.Tree(); root != nil && !seen[root.ID()] {
				markStateUses(root, height, 0, seen, uses, flags)
			}
		}
	}
	// A block's chain is the entry block it is reached from alone, through
	// blocks of one predecessor each, none a loop's header, whose values
	// write no frame register: by block ID, the entry's ID plus one, 0 for
	// none. clean is, by block ID, whether all of its values are such
	// (frameKept): a block of the chain past its first block reads the
	// slots as the entry found them up to its first value that is not.
	chain, clean := c.int32s(numBlocks(f)), c.bools(numBlocks(f))
	var sources []*ssa.Value // the phis of sources
	for _, b := range f.Blocks {
		switch {
		case len(b.Preds) == 0:
			chain[b.ID] = int32(b.ID) + 1
		case len(b.Preds) == 1 && !b.LoopHeader && clean[b.Preds[0].ID]:
			chain[b.ID] = chain[b.Preds[0].ID]
		}
		kept := chain[b.ID] != 0
		for _, v := range b.Values {
			if v.Type == ssa.Tagged && v.Shadow == nil {
				if o, ok := c.origin.Of(v); ok && (o == ssa.OriginAmbiguous || o == ssa.OriginHeap) {
					return fmt.Errorf("%w: %v merges two slots' values with no shadow", ErrUnsupported, v)
				}
			}
			fbit := lazyUsed
			if v.Op == ssa.OpPhi && v.Type == ssa.Source {
				sources = c.appendValue(sources, v) // its operands below
				continue
			}
			if v.Op == ssa.OpPhi {
				fbit |= lazyByPhi
			}
			for _, a := range v.Args {
				id := a.ID
				uses[id]++
				switch a.Op {
				case ssa.OpConst:
					if a.IC != nil && strictWith(v, a) {
						// Its bytes are the instruction's, and its word is made
						// for the call that compares it with a rope.
						continue
					}
				case ssa.OpBoxF64:
					if v.Op == ssa.OpPropWrite && !v.Global && !v.Upvalue &&
						v.Add() == nil && len(v.Adds()) == 0 && a == v.Args[1] && i32Boxed(a) != nil {
						// A plain property store can make the double from the
						// integer at the store, as an exit does.
						continue
					}
				case ssa.OpLoadCell:
					if flags[id]&lazyUsed != 0 {
						flags[id] |= reusedLoad
					}
				case ssa.OpObjectOf:
					if !c.localAMD64 && !addressUse(v, a) {
						flags[id] |= needsRef
					}
				case ssa.OpLoadSlot:
					// An unbox in the entry block or its chain before
					// the first frame write reads the slot directly.
					if v.Op != ssa.OpUnboxF64 || v.Block != a.Block && (!kept || chain[b.ID] != int32(a.Block.ID)+1) {
						flags[id] |= lazyElsewhere
					}
				}
				flags[id] |= fbit
			}
			if kept {
				kept = frameKept(v.Op)
			}
			if v.Shadow != nil && isKeepCell(v.Shadow) {
				uses[v.Shadow.ID]++
			}
			if v.Op == ssa.OpJoinCheck {
				for _, a := range v.Args {
					if a.Shadow != nil && !isKeepCell(a.Shadow) {
						uses[a.Shadow.ID]++
						flags[a.Shadow.ID] |= lazyUsed
					}
				}
			}
			ref(v.State)
			ref(v.LeftOut())
		}
		clean[b.ID] = kept
		if b.Control != nil {
			cid := b.Control.ID
			uses[cid]++
			if b.Kind != ssa.BlockReturn {
				flags[cid] |= lazyUsed
			}
			if b.Control.Op == ssa.OpObjectOf {
				flags[cid] |= needsRef
			}
			if b.Control.Op == ssa.OpLoadCell {
				flags[cid] |= reusedLoad
			}
			if b.Control.Op == ssa.OpLoadSlot {
				flags[cid] |= lazyElsewhere
			}
		}
		ref(b.State)
		ref(b.Header)
	}
	c.lazy = c.bools(n)
	c.deadSources(sources, uses, flags)
	// The registers past the parameters the code reads in memory, found in
	// the same walk (layRegHomes).
	homes := c.homesBegin()
	// An int32's conversion or constant element key that only lazy boxes or
	// element accesses use is made by none (i32Boxed, constIndex): decrement
	// uses directly and mark the value lazy once no other use remains.
	for _, b := range f.Blocks {
		for i, v := range b.Values {
			switch v.Op {
			case ssa.OpAndI32, ssa.OpOrI32, ssa.OpXorI32, ssa.OpAddI32, ssa.OpSubI32:
				// The first operand is read before the instruction needs
				// either scratch values or flags on both architectures.
				if x := v.Args[0]; x.Op == ssa.OpToInt32 {
					uses[x.ID]--
				}
			case ssa.OpPropWrite:
				if i > 0 && followsAddition(b.Values[i-1], v) {
					flags[v.ID] |= afterAddition
				}
			case ssa.OpHolderCell:
				// Escape analysis proved the receiver's prototype. Its
				// chain alone can now supply a protected method, even
				// for a new receiver on every turn of a loop.
				h := v.Holders()
				if h != nil && h.Method != 0 && h.MethodCell != 0 && c.enc.TagObject != 0 &&
					pairedPropertyLoad(b.Values[i:], uses) && c.chainDep(h.Holders[0]) {
					c.lazy[v.ID] = true
					flags[v.ID] |= methodWord
				}
			case ssa.OpPropCell:
				tail := b.Values[i:]
				if !pairedPropertyLoad(tail, uses) {
					break
				}
				returning := false
				if !f.GenEntry && b.Kind == ssa.BlockReturn && b.Control == tail[1] {
					returning = len(tail) == 2 && uses[b.Control.ID] == 1 ||
						len(tail) == 3 && tail[2].Op == ssa.OpCheckInit && tail[2].Args[0] == b.Control && uses[b.Control.ID] == 2
				}
				c.lazy[v.ID] = true
				if !returning && len(v.Cases()) != 0 && !v.Known && c.enc.NumOffset == 0 {
					flags[v.ID] |= tableCases(v, c.enc.TagObject)
				}
				if !returning && len(v.Cases()) == 0 && c.enc.TagObject != 0 {
					if h := v.Holders(); h != nil && h.Method != 0 && c.chainDep(h.Holders[0]) {
						flags[v.ID] |= methodWord
					}
				}
				if returning {
					c.lazy[b.Control.ID] = true
					if len(tail) == 3 {
						c.lazy[tail[2].ID] = true
					}
				}
			case ssa.OpObjectOf:
				if v.Index == 0 && !v.Known {
					x := v.Args[0]
					if x.Op == ssa.OpKept {
						x = x.Args[1]
					}
					// An inlined constructor takes its receiver from an
					// object pool. A failed take leaves at the call.
					if x.Op == ssa.OpCall && len(x.Calls()) == 1 && x.Calls()[0].Receiver {
						flags[v.ID] |= knownTag
					}
					if x.Op == ssa.OpLoadCell {
						if cell := x.Args[0]; (cell.Op == ssa.OpPropCell || cell.Op == ssa.OpHolderCell) && flags[cell.ID]&(methodWord|selectedMethod) != 0 {
							flags[v.ID] |= knownTag
						}
					}
				}
				if !c.localAMD64 && uses[v.ID] > 1 && v.Index == 0 && flags[v.ID]&needsRef == 0 {
					flags[v.ID] |= receiverAddr
				}
				// Which object it is asks its value's word alone.
				if v.Index == 0 && uses[v.ID] == 1 && i+1 < len(b.Values) && c.enc.TagObject != 0 {
					if is := b.Values[i+1]; is.Op == ssa.OpSameObject && is.Index == 0 && is.Args[0] == v && is.State == v.State && is.Aux == v.Aux {
						c.lazy[v.ID] = true
						flags[v.ID] |= wordKnown
						// If the identity check itself disappears, only
						// frame states need this method. Its immutable
						// copy keeps the object alive across calls.
						if x := v.Args[0]; x.Op == ssa.OpLoadCell && flags[x.ID]&reusedLoad == 0 {
							cell := x.Args[0]
							if flags[cell.ID]&methodWord != 0 && (cell.Op == ssa.OpHolderCell || cell.MethodCell() != 0) && uint64(cell.Holders().Method) == is.Const.Bits {
								c.lazy[x.ID] = true
							}
						}
					} else if (is.Op == ssa.OpPropRead || is.Op == ssa.OpPropCell) &&
						is.Args[0] == v && is.Const.Bits != 0 && !is.Tries() && !is.Megamorphic() &&
						is.Holders() == nil && len(is.Cases()) == 0 {
						c.lazy[v.ID] = true
						flags[v.ID] |= directReceiver
					}
				}
			case ssa.OpStringProp:
				if i+1 < len(b.Values) && uses[v.ID] == 1 {
					if load := b.Values[i+1]; load.Op == ssa.OpLoadCell && load.Args[0] == v {
						c.lazy[v.ID] = true
					}
				}
			case ssa.OpElemCell:
				// Its hole's check has read the word its load is of.
				if i+1 < len(b.Values) && uses[v.ID] == 1 {
					if load := b.Values[i+1]; load.Op == ssa.OpLoadCell && load.Args[0] == v {
						c.lazy[v.ID] = true
					}
				}
			case ssa.OpConstSource:
				c.lazy[v.ID] = true
				homes.mark(c, b, v)
			case ssa.OpBoxObject:
				c.lazy[v.ID] = true
			case ssa.OpLocalCell:
				// A fixed displacement from the window.
				c.lazy[v.ID] = true
			case ssa.OpCallCell:
				// A call's keep cell's address no phi merges: made where it
				// is read, from the operands' register (keepCellIndex), in
				// no register of its own.
				if _, ok := keepCellIndex(v); ok && flags[v.ID]&lazyByPhi == 0 {
					c.lazy[v.ID] = true
				}
			case ssa.OpConst, ssa.OpBoxBool, ssa.OpConstCell:
				// A string constant's cell may be its word's shadow alone.
				if flags[v.ID]&lazyUsed == 0 {
					c.lazy[v.ID] = true
				}
			case ssa.OpBoxF64:
				if flags[v.ID]&lazyUsed == 0 {
					c.lazy[v.ID] = true
					if x := v.Args[0]; x.Op == ssa.OpI32ToF64 {
						if uses[x.ID]--; uses[x.ID] == 0 {
							c.lazy[x.ID] = true
							// An unused box won't materialize the int32
							// either. A frame state counts as a use.
							if uses[v.ID] == 0 && x.Args[0].Op == ssa.OpAndI32 && x.Uses == 1 {
								uses[x.Args[0].ID]--
							}
						}
					}
				}
			case ssa.OpElemRead, ssa.OpElemWrite, ssa.OpElemStore, ssa.OpBigElemRead, ssa.OpBigElemWrite:
				if v.Op == ssa.OpElemWrite && v.Known && v.Index != ssa.StoreFresh && readBeforeWrite(b.Values[:i], v) {
					flags[v.ID] |= readSlot
				}
				// A constant only element reads and writes name, as the key:
				// a part of their instructions (constIndex), whose double a
				// call of Go takes as its bits (keyBits).
				if x := v.Args[1]; x.Op == ssa.OpConstF64 {
					if _, ok := constIndex(x); ok {
						if uses[x.ID]--; uses[x.ID] == 0 {
							c.lazy[x.ID] = true
						}
					}
				} else if v.Op == ssa.OpElemRead && v.Known && x.Type == ssa.Float64 && x.Block == b {
					flags[x.ID] |= readIndex
					if b.LoopHeader && (x.Op == ssa.OpPhi || x.Op == ssa.OpAddF64 || x.Op == ssa.OpSubF64) {
						c.indexStep(x)
					}
				}
			case ssa.OpConstI32:
				// Made where it is used, as an immediate where it can be
				// (truncInts' constants, shifts' counts); a phi's needs
				// its location.
				if flags[v.ID]&lazyByPhi == 0 {
					c.lazy[v.ID] = true
				}
			case ssa.OpLoadSlot:
				// A typed code's raw slot's, loaded where it is, never
				// lazily: materialize makes a word.
				if flags[v.ID]&lazyElsewhere == 0 && v.Type == ssa.Tagged {
					c.lazy[v.ID] = true
				}
				homes.mark(c, b, v)
			case ssa.OpKept:
				// A BigInt's box only frame states name, which exits make
				// of the BigInt (exitBig), as V8's deoptimizer
				// materializes it: neither it nor its cell is made.
				if box, cell := v.Args[1], v.Args[0]; box.Op == ssa.OpBigBox && flags[v.ID]&lazyUsed == 0 && box.Uses == 2 && cell.Uses == 1 {
					c.lazy[v.ID], c.lazy[box.ID], c.lazy[cell.ID] = true, true, true
				}
			case ssa.OpCall, ssa.OpTailSelf, ssa.OpAwaitReady:
				c.noteHeaderOp(v)
			}
		}
	}
	c.layRegHomes(homes)
	c.findFused(uses)
	c.intOther = uses
	return nil
}

// deadSources marks the phis of sources that nothing reads as never made
// (lazy), and counts the operands of the others (findLazy's uses and flags). A
// value's shadow is no use of it: an exit writes the value's word, wherever that
// was read. Only a join's check looks at the cell again (OpJoinCheck).
func (c *core) deadSources(phis []*ssa.Value, uses []int32, flags []byte) {
	for _, v := range phis {
		c.lazy[v.ID] = true
	}
	live := phis[:0:0]
	for _, v := range phis {
		if uses[v.ID] != 0 {
			c.lazy[v.ID] = false
			live = c.appendValue(live, v)
		}
	}
	for len(live) != 0 {
		v := live[len(live)-1]
		live = live[:len(live)-1]
		for _, a := range v.Args {
			c.steps++
			uses[a.ID]++
			flags[a.ID] |= lazyUsed | lazyByPhi
			if a.Op == ssa.OpPhi && a.Type == ssa.Source && c.lazy[a.ID] {
				c.lazy[a.ID] = false
				live = c.appendValue(live, a)
			}
		}
	}
}

// markStateUses reads each distinct node once. Shared nodes cover the
// same slot range in every state. One extra use per leaf entry excludes
// a value from every fold that needs its ordinary uses to be exhaustive.
func markStateUses(nd *ssa.SlotNode, height, base int, seen []bool, uses []int32, flags []byte) {
	seen[nd.ID()] = true
	mask := nd.Mask()
	if height != 0 {
		for _, child := range nd.Kids() {
			if !seen[child.ID()] {
				start := base + bits.TrailingZeros64(mask)<<(height*ssa.SlotShift)
				markStateUses(child, height-1, start, seen, uses, flags)
			}
			mask &= mask - 1
		}
		return
	}
	for _, v := range nd.Vals() {
		uses[v.ID]++
		switch v.Op {
		case ssa.OpLoadSlot:
			if v.Aux != base+bits.TrailingZeros64(mask) {
				flags[v.ID] |= lazyElsewhere | otherSlot
			}
		}
		mask &= mask - 1
	}
}

// pairedPropertyLoad is a guarded property followed by the load that
// takes its cell as operand and shadow. Nothing else takes the address.
func pairedPropertyLoad(values []*ssa.Value, uses []int32) bool {
	if len(values) < 2 {
		return false
	}
	cell, load := values[0], values[1]
	return (cell.Const.Bits != 0 || cell.Op == ssa.OpHolderCell) && !cell.Tries() && !cell.Megamorphic() &&
		load.Op == ssa.OpLoadCell && load.Args[0] == cell && load.Shadow == cell && uses[cell.ID] == 1
}

// tableCases selects a table slot by Ref or, if every chain protects
// its method, the word itself. Each arm takes its own chain dependency.
func tableCases(v *ssa.Value, tag uint64) byte {
	h := v.Holders()
	if h == nil || h.Table == 0 || h.Holders[0].Cell == 0 {
		return 0
	}
	methods := tag != 0 && h.Method != 0
	for i := range v.Cases() {
		k := &v.Cases()[i]
		if k.Table == 0 || k.Holders[0].Cell == 0 {
			return 0
		}
		methods = methods && k.Method != 0
	}
	if methods {
		return indexedTable | selectedMethod
	}
	return indexedTable
}

// addressUse reports whether v takes obj through propertyBase.
// A miss that searches the object, a transition and a call to Go
// can all need the original Ref.
func addressUse(v, obj *ssa.Value) bool {
	switch v.Op {
	case ssa.OpPropCell, ssa.OpPropRead:
		return v.Args[0] == obj && v.Const.Bits != 0 && !v.Tries() && !v.Megamorphic()
	case ssa.OpPropWrite:
		return v.Args[0] == obj && !v.Global && !v.Upvalue &&
			v.Add() == nil && len(v.Adds()) == 0 && fixedPropertyWrite(v)
	}
	return false
}

// fixedPropertyWrite reports whether the store and its barrier know the
// slot. Operands after the receiver and value are live cells a store
// may overwrite. They say nothing about the receiver's shape.
func fixedPropertyWrite(v *ssa.Value) bool {
	return v.Const.Bits != 0 && v.Holders() == nil && len(v.Cases()) == 0 && !v.Megamorphic()
}

// holderSlot splits the first case's index between the address holder
// makes and the displacement a load can take itself. Only a single
// case with no fallback has one displacement on every path.
func (c *core) holderSlot(v *ssa.Value) (index, disp int32) {
	if v.MethodCell() != 0 {
		return 0, 0
	}
	if len(v.Cases()) == 0 && !v.Megamorphic() && (c.pairedCell(v) || v.Op == ssa.OpPropRead) {
		return 0, int32(v.Index) * c.enc.ValueSize
	}
	return int32(v.Index), 0
}

// pairedCell reports whether a property's guard leaves its cell to the load
// that follows it, at pairAt from pairBase.
func (c *core) pairedCell(cell *ssa.Value) bool {
	return cell != nil && (cell.Op == ssa.OpPropCell || cell.Op == ssa.OpHolderCell || cell.Op == ssa.OpStringProp) && c.isLazy(cell)
}

// methodReceiver reports whether the property read that gave the
// call its callee already checked the receiver was an object. A
// tentative check may instead have left the read to a fallback.
func methodReceiver(load, recv *ssa.Value) bool {
	if load == nil {
		return false
	}
	if load.Op == ssa.OpKept {
		load = load.Args[1]
	}
	if load.Op != ssa.OpLoadCell {
		return false
	}
	cell := load.Args[0]
	if cell.Op != ssa.OpPropCell || len(cell.Args) == 0 || cell.Tries() {
		return false
	}
	obj := cell.Args[0]
	return obj.Op == ssa.OpObjectOf && obj.Index == 0 && obj.Args[0] == recv
}

// methodIs reports a load of exactly the object the call expects. A
// write to the protected slot breaks the chain as a layout change does.
// A call can still read the word after a write. Where only frame states
// need it, the code holds a copy (findLazy).
func (c *core) methodIs(load *ssa.Value, object uint64) bool {
	if load.Op == ssa.OpKept {
		// The keep changes where an exit finds the word, not which
		// method the property load read.
		load = load.Args[1]
	}
	if load.Op != ssa.OpLoadCell {
		return false
	}
	cell := load.Args[0]
	if cell.Op == ssa.OpHolderCell {
		return c.isLazy(cell) && uint64(cell.Holders().Method) == object
	}
	if cell.Op != ssa.OpPropCell || cell.Tries() || cell.Megamorphic() || len(cell.Cases()) != 0 {
		return false
	}
	h := cell.Holders()
	return h != nil && h.Method != 0 && uint64(h.Method) == object && c.chainDep(h.Holders[0])
}

// knownObject reports whether v is an object's guard with no code of its own:
// the guard that follows it, of which object it is (OpSameObject), compares
// the value's whole word, its tag with the rest, and nothing else reads the
// address.
func (c *core) knownObject(v *ssa.Value) bool {
	return v.Op == ssa.OpObjectOf && c.useFlags[v.ID]&wordKnown != 0
}

// elemWord reports whether an element's guard leaves the element's word for
// the load that follows it, which is all that reads the cell.
func (c *core) elemWord(cell *ssa.Value) bool {
	return cell.Op == ssa.OpElemCell && c.isLazy(cell)
}

// frameKept reports whether a value of op leaves the frame's registers as
// they are, in its code and in whatever it may call (findLazy's chain): a
// load, a constant, a number's box, unboxing or arithmetic, and a
// function's or a block's poll, which is no loop's back edge's and has Go
// write nothing into the frame (only a back edge's poll rehomes,
// findRehomes). Each may exit, which leaves native code: an exit's record
// writes the frame, the code goes on in the interpreter, never past it.
func frameKept(op ssa.Op) bool {
	switch op {
	case ssa.OpLoadSlot, ssa.OpConst, ssa.OpConstF64, ssa.OpConstI32, ssa.OpConstI64, ssa.OpConstSource,
		ssa.OpBoxF64, ssa.OpBoxBool, ssa.OpUnboxF64, ssa.OpPoll,
		ssa.OpAddF64, ssa.OpSubF64, ssa.OpMulF64, ssa.OpDivF64, ssa.OpNegF64, ssa.OpTruthF64, ssa.OpCmpF64, ssa.OpNot,
		ssa.OpToInt32, ssa.OpAndI32, ssa.OpOrI32, ssa.OpXorI32, ssa.OpShlI32, ssa.OpSarI32, ssa.OpShrU32,
		ssa.OpNotI32, ssa.OpMulI32, ssa.OpClz32, ssa.OpI32ToF64, ssa.OpU32ToF64, ssa.OpBoolToF64, ssa.OpBoolToI32,
		ssa.OpAddI32, ssa.OpSubI32, ssa.OpCmpI32, ssa.OpCheckI32, ssa.OpAddI32Ov, ssa.OpSubI32Ov,
		ssa.OpSqrtF64, ssa.OpAbsF64, ssa.OpMaxF64, ssa.OpMinF64, ssa.OpFloorF64, ssa.OpCeilF64, ssa.OpTruncF64,
		ssa.OpRoundF64, ssa.OpSignF64, ssa.OpFroundF64:
		return true
	}
	return false
}

// loopNullish reports a test of a loaded or merged word whose non-null
// arm leads into a loop. A traversal normally follows an object on
// every iteration but the last. Test its tag before the two constants.
func loopNullish(v *ssa.Value) bool {
	b := v.Block
	return b.Kind == ssa.BlockIf && b.Control == v && b.Succs[1].LoopHeader &&
		(v.Args[0].Op == ssa.OpLoadCell || v.Args[0].Op == ssa.OpPhi)
}

// fusable reports whether a boolean operation can be computed by a branch
// as its test, as a compare and a conditional jump (each backend's test),
// and whether it is pure: it reads nothing but its operands, in their
// locations, nor exits, so that what is emitted between it and the branch
// changes nothing it reads, its operands kept live to the branch.
func fusable(op ssa.Op) (ok, pure bool) {
	switch op {
	case ssa.OpNot, ssa.OpTruthF64, ssa.OpCmpF64, ssa.OpCmpI64, ssa.OpCmpI32, ssa.OpEqWord, ssa.OpStrictNullish, ssa.OpCellNone, ssa.OpObjectIs, ssa.OpTailShallow:
		return true, true
	case ssa.OpLooseNullish, ssa.OpEqTagged, ssa.OpTypeIs, ssa.OpInstanceOf, ssa.OpTruth, ssa.OpKeyIs, ssa.OpCodeIs:
		// They read the objects and strings their operands are, through
		// where they came from (origin.go), and exit to their states: they
		// are fused only where nothing is emitted after them in the block.
		return true, false
	}
	return false, false
}

// findFused marks the values an If block's branch computes itself (fused):
// its control, if it is a comparison or a test (fusable) that nothing but
// the branch uses -- no other value, no frame state, no other block -- and,
// through an OpNot so fused, which only swaps the branch's targets, its
// operand, as far as the chain goes. Such a value needs no location: the
// branch jumps on the flags it sets, where a boolean had been set from
// them, and tested again.
func (c *core) findFused(uses []int32) {
	n := c.f.NumValues()
	c.fused = c.bools(n)
	for _, b := range c.f.Blocks {
		if b.Kind != ssa.BlockIf {
			continue
		}
		for v := b.Control; v != nil && v.Block == b && uses[v.ID] == 1 && !c.lazy[v.ID] && v.Shadow == nil; {
			ok, pure := fusable(v.Op)
			if !ok || !pure && !c.lastEmitted(b, v) {
				break
			}
			c.fused[v.ID], c.lazy[v.ID] = true, true
			if v.Op == ssa.OpLooseNullish && loopNullish(v) {
				c.loopReceiver(b.Succs[1])
			}
			if v.Op == ssa.OpCmpI32 {
				// (x & mask) == 0 or != 0. The test reads x at the
				// branch, and no other use needs the masked result.
				x, y := v.Args[0], v.Args[1]
				op := ir.Operator(v.Aux &^ ssa.CmpUnsigned)
				if (op == ir.Eq || op == ir.Ne) && y.Op == ssa.OpConstI32 && uint32(y.Const.Bits) == 0 &&
					x.Op == ssa.OpAndI32 && x.Block == b && uses[x.ID] == 1 && x.Shadow == nil && x.Args[1].Op == ssa.OpConstI32 {
					c.fused[x.ID], c.lazy[x.ID] = true, true
					if a := x.Args[0]; a.Op == ssa.OpToInt32 {
						// No longer a scratch conversion at the AND.
						uses[a.ID]++
					}
				}
			}
			if v.Op != ssa.OpNot {
				break
			}
			v = v.Args[0]
		}
	}
}

// loopReceiver recognizes a traversal whose entry and back edge
// both test the word the header takes as its receiver. A non-null
// primitive would fail the first object guard. Leave at the test
// instead, before moving the word into the phi.
func (c *core) loopReceiver(h *ssa.Block) {
	if len(h.Preds) != 2 {
		return
	}
	for _, p := range h.Preds {
		v := p.Control
		if v == nil || v.Block != p || v.Op != ssa.OpLooseNullish || !c.isFused(v) ||
			!loopNullish(v) || v.State == nil || p.Succs[1] != h || p.Succs[0] == h {
			return
		}
	}
	for _, v := range h.Values {
		switch v.Op {
		case ssa.OpPhi, ssa.OpKeep, ssa.OpKept:
			continue
		case ssa.OpObjectOf:
			x := v.Args[0]
			if x.Op == ssa.OpKept {
				x = x.Args[1]
			}
			if v.Index != 0 || v.Known || c.knownObject(v) || x.Op != ssa.OpPhi || x.Block != h ||
				x.Args[0] != h.Preds[0].Control.Args[0] || x.Args[1] != h.Preds[1].Control.Args[0] {
				return
			}
			c.useFlags[v.ID] |= knownTag
			for _, p := range h.Preds {
				c.useFlags[p.Control.ID] |= loopObject
			}
		}
		return
	}
}

// lastEmitted reports whether v is the last value of b emitted: what
// follows it is lazy, fused values included.
func (c *core) lastEmitted(b *ssa.Block, v *ssa.Value) bool {
	for i := len(b.Values) - 1; i >= 0; i-- {
		w := b.Values[i]
		if w == v {
			return true
		}
		if !c.lazy[w.ID] || w.Op == ssa.OpPhi {
			return false
		}
	}
	return false
}

// emptyEdge reports whether the edge from from to to does nothing -- no
// phi moves, as phiSchedule finds them, and no poll -- so that a branch
// can jump to to itself.
// flushIn is the loop counting its budget in a register whose register
// the start of b stores back (budgetFlush), or -1: of a block outside
// every such loop whose one predecessor is in one -- a loop's way out
// to a block of its own. Stored there, not on the edge, the edge moves
// nothing and the loop's test jumps straight to the block: the edge's
// code, out of line (leaves), had cost a loop entered for few turns a
// jump there and one back each time it left. Not a loop's header, which
// a back edge goes to, polling on the way, as an outer loop's entered by
// its back edge alone: the poll, Go's, comes before the block's start,
// and the budget is stored on the edge before it.
func (c *core) flushIn(b *ssa.Block) int {
	if len(c.budgets) == 0 || len(b.Preds) != 1 || b.LoopHeader || c.loopBudget(b) >= 0 {
		return -1
	}
	if f := c.loopBudget(b.Preds[0]); f >= 0 && c.budgetReg(f) >= 0 {
		return f
	}
	return -1
}

func (c *core) emptyEdge(from, to *ssa.Block) bool {
	idx := -1
	for i, p := range to.Preds {
		if p == from {
			idx = i
		}
	}
	if idx < 0 || to.LoopHeader && to.Backedge[idx] {
		return false
	}
	if c.c2LoopOfBlock(from) != c.c2LoopOfBlock(to) {
		// Into or out of a C2 loop: its count charged (edge).
		return false
	}
	if f, t := c.budgetReg(c.loopBudget(from)), c.budgetReg(c.loopBudget(to)); (f >= 0 || t >= 0) && c.loopBudget(from) != c.loopBudget(to) && (t >= 0 || c.flushIn(to) != c.loopBudget(from)) {
		// Into or out of a loop that counts its budget in a register: the
		// register loaded, or stored back (edge).
		return false
	}
	for _, phi := range to.Values {
		if phi.Op != ssa.OpPhi {
			break
		}
		if _, ok := c.loc(phi); !ok {
			continue // dead
		}
		if src := phi.Args[idx]; c.isLazy(src) || c.locAt(src) != c.locAt(phi) {
			return false
		}
	}
	return true
}

// leaves reports whether the edge from b to to leaves a loop that the
// edge from b to other stays in: an If's way out of a loop, which branch
// lays out with the cold code, so that the loop's way falls through from
// the test rather than jumping past the edge's code on every turn -- an
// edge that had moved nothing, until it stored a loop's budget register
// back (edge), had put a taken branch in microbench's prop_read's turn.
// The way out runs once a loop's entry, through a jump there and one
// back.
func (c *core) leaves(b, to, other *ssa.Block) bool {
	m := c.loopMasks()
	return m[b.ID]&^m[to.ID]&m[other.ID] != 0
}

// activeRange carries the assigned register, spill cost and active register end
// beside the interval (for a pre-split interval, end is its last real use).
type activeRange struct {
	*interval
	reg, cost, end int
	cur, bound     int32
}

// scanState is what allocate's hints and its scan (scan) share: the phi
// groups' tables -- gm, their members in pool, wnext, wait and waiting
// (allocate's hints) -- and what the scan reads of the allocation so
// far. It is the core's, so that the scan, a function of its own, keeps
// its state off allocate's frame: allocate's frame is past 4 KB, and two
// of its stack slots 4,096 bytes apart, one stored and the other loaded
// soon after, are taken for one by the store's forwarding on Zen 5 and
// wait for it -- which made the scan 21% to 55% longer in one build and
// nothing in the next, with no change to its code (TestScanFrame).
type scanState struct {
	c     *core
	gm    []gmember
	pool  []uint64
	wnext []int32
	// wait is, by class and register, the head of the list of the groups
	// that wait for it (1 plus a root, 0 for none), linked through wnext;
	// waiting counts, by class and register, the groups on its wait list
	// with members still to come.
	wait, waiting [2][64]int32
	rec           []useRec
	phiOf         []*ssa.Value
	inOrder       []bool
	// The scan's input: the intervals of each class in order of start
	// (ord, the general registers' first) and the roots of their groups
	// (rootIn), the intervals by value ID (iv), how often the positions
	// up to each run (run), the spill classes and the calls' saves.
	start     []int
	ord       []*interval
	rootIn    []int
	n, floats int
	// words are ord's of a type that may be a reference: a tagged word or an
	// address, which the calls' maps ask for (liveChanges).
	words  []*interval
	nv     int
	iv     []interval
	run    []uint64
	sclass *spillClasses
	saves  callSaves
	// spilled holds every interval that needs a slot, by register class.
	spilled [2][]*interval
	// Exact multi-range lifetimes for cross-block values with holes (holes.go).
	ranges      []liveRange
	rref        []rangeRef
	hasHoles    bool
	inactiveBuf [32]activeRange
	// gave is, by place in ord, 1 plus the register the scan gave the
	// interval there, or 0. One the scan spills later keeps it: a reader
	// takes each in the register still (coalesceRegs).
	gave []uint8
	// carried marks, by place among the groups' members (useRec's mid),
	// the phis of the webs their loops carry unread (carriedWebs), or is
	// nil for none.
	carried []bool
}

// members is root r's members, in order of start.
func (sc *scanState) members(r int) []uint64 { return sc.pool[sc.gm[r].off:][:sc.gm[r].n] }

// find is the root of member i's group.
func (sc *scanState) find(i int) int {
	if g := sc.gm[i].group; g != 0 {
		return int(g) - 1
	}
	return i
}

// root is the root of v's group, or -1 for a value of none.
func (sc *scanState) root(v *ssa.Value) int {
	if m := sc.rec[v.ID].mid; m != 0 {
		return sc.find(int(m) - 1)
	}
	return -1
}

// phiAt is the block of a phi that is a member, or nil.
func (sc *scanState) phiAt(v *ssa.Value) *ssa.Block {
	if sc.rec[v.ID].mid != 0 {
		return v.Block
	}
	return nil
}

// weight is how often an edge into b, from its i'th predecessor, runs
// against the function's entry (allocate's weight).
func (sc *scanState) weight(b *ssa.Block, i int) int {
	masks := sc.c.loopMasks()
	return edgeWeights[min(bits.OnesCount64(masks[b.ID]&masks[b.Preds[i].ID]), 3)]
}

// spoken reports whether reg is spoken for to a value of group self
// (-1 for none), start s and end e, whose hint to it is the edge into
// hb from its hi'th predecessor -- for hi -1, the one ha is the phi
// hp's argument at, found only if a group asks -- or which has none
// (hb nil): where a group waiting for it, but self, has a member to
// come that begins in s..e, the first of its members to begin at s or
// later.
func (sc *scanState) spoken(k, reg, s, e, self int, hb *ssa.Block, hi int, hp, ha *ssa.Value) bool {
	if hb == nil {
		n := sc.waiting[k][reg]
		if self >= 0 && sc.gm[self].end == int32(reg)+1 && sc.gm[self].room > 0 {
			n--
		}
		return n > 0
	}
	hw := -1 // the hint's weight, once a group asks for it
	prev := -1
	for w := sc.wait[k][reg]; w != 0; {
		sc.c.steps++
		r := int(w) - 1
		nx := sc.wnext[r]
		if sc.gm[r].room == 0 {
			if prev < 0 {
				sc.wait[k][reg] = nx
			} else {
				sc.wnext[prev] = nx
			}
			w = nx
			continue
		}
		if r != self && int(sc.gm[r].last) >= s && int(sc.gm[r].start) <= e {
			if hw < 0 {
				if hi < 0 {
					hi = slices.Index(hp.Args, ha)
				}
				hw = sc.weight(hb, hi)
			}
			ms := sc.members(r)
			if i, _ := slices.BinarySearch(ms, uint64(s)<<32); int(sc.gm[r].weight) > hw && i < len(ms) && int(ms[i]>>32) <= e {
				return true
			}
		}
		prev, w = r, nx
	}
	return false
}

// placed notes that a member of group r, of class k, was given
// register reg, or -1 for none.
func (sc *scanState) placed(k, reg, r int) {
	if r >= 0 {
		sc.placeGroup(k, reg, r)
	}
}

func (sc *scanState) placeGroup(k, reg, r int) {
	if reg >= 0 && sc.gm[r].end == 0 && sc.gm[r].room > 1 && !sc.spoken(k, reg, int(sc.gm[r].start), int(sc.gm[r].last), r, nil, 0, nil, nil) {
		sc.gm[r].end = int32(reg) + 1
		sc.wnext[r], sc.wait[k][reg] = sc.wait[k][reg], int32(r)+1
		sc.waiting[k][reg]++
	}
	if sc.gm[r].room--; sc.gm[r].room == 0 && sc.gm[r].end != 0 {
		sc.waiting[k][sc.gm[r].end-1]--
	}
}

// hinted is the register free holds that the value of interval it, of
// class k and group r, is to share, or -1: its group's, else a phi's or
// an argument's (above), not spoken for.
func (sc *scanState) hinted(it *interval, k, r int, free []int, blocked uint32) int {
	if r >= 0 {
		if g := sc.gm[r].end; g != 0 {
			reg := int(g) - 1
			if blocked&(1<<reg) == 0 {
				if i := slices.Index(free, reg); i >= 0 {
					return i
				}
			}
		}
	}
	v := it.v
	want := func(x *ssa.Value, hb *ssa.Block, hi int) int {
		if x == nil || !sc.c.hasLoc[x.ID] {
			return -1
		}
		if l := sc.c.locAt(x); l.reg >= 0 && blocked&(1<<l.reg) == 0 && !sc.spoken(k, l.reg, it.start, it.end, r, hb, hi, x, v) {
			if i := slices.Index(free, l.reg); i >= 0 {
				return i
			}
		}
		return -1
	}
	if v.Op == ssa.OpPhi {
		for j, a := range v.Args {
			if i := want(a, sc.phiAt(v), j); i >= 0 {
				return i
			}
		}
	}
	if p := sc.phiOf[v.ID]; p != nil {
		return want(p, sc.phiAt(p), -1)
	}
	return -1
}

// scan is allocate's linear scan of each class's intervals (scanState's
// ord), in a function of its own, its state off allocate's frame
// (scanState). It decides which intervals get registers and records each
// spill. The slots get their physical names after both classes have run.
func (c *core) scan(sc *scanState) {
	iv, rec, run, gm, phiOf, inOrder := sc.iv, sc.rec, sc.run, sc.gm, sc.phiOf, sc.inOrder
	ord, rootIn, n, floats, nv := sc.ord, sc.rootIn, sc.n, sc.floats, sc.nv
	masks := c.loopMasks()
	c.used, c.usedList = [2]uint64{}, [2][]int{}
	c.locs, c.hasLoc = c.locList(nv), c.bools(nv)
	saves := sc.saves
	sc.gave = c.bytes(n)
	for k, float := range [2]bool{false, true} {
		regs := c.gprs
		if float {
			regs = c.fprs
		}
		free := append(c.ints(len(regs))[:0], regs...)
		cls, roots, gave := ord[:n-floats], rootIn[:n-floats], sc.gave[:n-floats]
		if float {
			cls, roots, gave = ord[n-floats:], rootIn[n-floats:], sc.gave[n-floats:]
		}
		var entries [32]activeRange
		active := entries[:0]
		inactive := sc.inactiveBuf[:0]
		spilled := c.intervalRefs(len(cls))[:0]
		nf := c.f.NumValues()
		// idleAcross is, for budget interval it, the active interval of
		// least cost in a slot that no value or control of its
		// loop's blocks reads, or -1: a value the loop carries for its
		// exits' states, which read its slot as well, and the code after
		// it. What each loop reads (loopReads) is found once, in one walk,
		// at the first ask.
		var readBy []uint64
		idleAcross := func(it *interval) int {
			k := it.v.ID - nf
			if float || k < 0 || k >= len(c.budgets) || k >= 64 || len(active) == 0 {
				return -1
			}
			if readBy == nil {
				readBy = c.loopReads(nf)
			}
			best := -1
			for i, a := range active {
				if a.v.ID >= nf || c.locs[a.v.ID].spill >= 0 || readBy[a.v.ID]&(1<<k) != 0 {
					continue
				}
				if best < 0 || active[i].cost < active[best].cost || active[i].cost == active[best].cost && active[i].end > active[best].end {
					best = i
				}
			}
			return best
		}
		// inSlot is what x costs in a slot (useRec's cost), less, where a
		// phi it is an argument of, or an argument of it, is in a slot x
		// may share (slot's related), twice their edge's weight: the
		// edge's move, counted in cost as a slot's load or store, is none
		// if x shares the slot, and one if x stays in a register. What x
		// may share ended before x began, its place settled, so inSlot is
		// found once for each interval, as it begins. Spilling by cost
		// alone, Octane zlib's code read and wrote slots at its edges 5%
		// more often than spilling by ends had (counted in its code), and
		// ran 1.6% slower; so, 7% less often.
		inSlot := func(x *ssa.Value) int {
			// spilled reports whether y is in a slot that x may share: y's
			// interval ends before x's begins.
			spilled := func(y *ssa.Value) bool {
				if !c.hasLoc[y.ID] {
					return false
				}
				l := c.locAt(y)
				return l.reg < 0 && l.spill >= 0 && iv[y.ID].end < iv[x.ID].start
			}
			w := int(rec[x.ID].cost)
			if x.Op == ssa.OpPhi && x.ID < nf {
				for i, a := range x.Args {
					if a != x && inOrder[x.Block.Preds[i].ID] && spilled(a) {
						w -= 2 * sc.weight(x.Block, i)
					}
				}
			} else if p := phiOf[x.ID]; p != nil && spilled(p) {
				for i, a := range p.Args {
					if a == x && inOrder[p.Block.Preds[i].ID] {
						w -= 2 * sc.weight(p.Block, i)
					}
				}
			}
			return w
		}
		// edgeStubs is what x, a phi or a phi's argument, adds in a slot
		// to the edges in loops between it and a partner already in a
		// register -- the phi it is an argument of, or an argument of it --
		// from a block of two successors: the move, counted in x's cost
		// as a slot's access, is made in a stub of the edge's own, which
		// the branch jumps to and which jumps on, a jump a turn its cost
		// had not counted. A loop phi in its slot for the calls it lives
		// across, its partner around the back edge in a register, had
		// the back edge go through such a stub at every turn
		// (for_in_break, its outer loop entered at two blocks, 3.7%
		// slower than with both in registers).
		edgeStubs := func(x *ssa.Value) int {
			inReg := func(y *ssa.Value) bool {
				return y != x && c.hasLoc[y.ID] && c.locAt(y).reg >= 0
			}
			stub := func(b *ssa.Block, i int) int {
				if pr := b.Preds[i]; inOrder[pr.ID] && len(pr.Succs) > 1 && masks[b.ID]&masks[pr.ID] != 0 {
					return sc.weight(b, i)
				}
				return 0
			}
			w := 0
			if x.Op == ssa.OpPhi && x.ID < nf {
				for i, a := range x.Args {
					if inReg(a) {
						w += stub(x.Block, i)
					}
				}
			}
			if p := phiOf[x.ID]; p != nil && inReg(p) {
				for i, a := range p.Args {
					if a == x {
						w += stub(p.Block, i)
					}
				}
			}
			return w
		}
		// splitCost is what splitting x at position at costs (below): its
		// slot's store where it is made, weighed as its block; and whether
		// it may be split there -- a value that is no phi, nor a call's
		// result or a keep's, made in a register by its own operation,
		// whose uses but frame states' are all in its block and before at
		// (useRec's real and slotFar).
		splitCost := func(x *ssa.Value, at int) (int, bool) {
			r := &rec[x.ID]
			if x.ID >= nf || x.Op == ssa.OpPhi || r.slot&(slotMade|slotFar) != 0 || int(r.real) >= at || c.isFused(x) {
				return 0, false
			}
			switch x.Op {
			case ssa.OpCall, ssa.OpMathCall, ssa.OpKeep, ssa.OpKept, ssa.OpBigBox, ssa.OpNewTarget, ssa.OpCallCell, ssa.OpBigCell:
				return 0, false
			}
			return edgeWeights[min(bits.OnesCount64(masks[r.def-1]), 3)], true
		}
		// minEnd is at most the soonest an active interval ends: none
		// ends before an interval that starts no later, and the active
		// are looked at only once one may.
		minEnd := math.MaxInt
		minInact := math.MaxInt
		saves.next = 0
		scratchEnd, stackEnd, budgetEnd := -1, -1, -1
		for j, it := range cls {
			operands := c.reusableOperands(it.v)
			if float && !c.localAMD64 && len(operands) == 2 && len(free) != 0 {
				// Give successive operations on a local temporary distinct
				// destinations when there is room. A phi can keep its
				// register across a turn of its loop.
				if left := operands[0]; left.Block == it.v.Block && left.Op != ssa.OpPhi {
					operands = operands[1:]
				}
			}
			if minEnd < it.start || minEnd == it.start && len(operands) != 0 {
				var dying [2]int
				nDying := 0
				kept := 0
				minEnd = math.MaxInt
				c.steps += len(active)
				for i, a := range active {
					if e := a.end; e < it.start {
						free = append(free, a.reg)
					} else if e == it.start && slices.Contains(operands, a.v) {
						// Free a dying operand after the strictly expired
						// intervals: the scan prefers the last freed.
						dying[nDying] = a.reg
						nDying++
					} else if a.cur >= 0 {
						if int(a.bound) >= it.start {
							if kept != i {
								active[kept] = a
							}
							kept++
							minEnd = min(minEnd, int(a.bound))
							continue
						}
						rs := sc.rangesOf(a.v.ID)
						for int(a.cur) < len(rs) && int(rs[a.cur].to) < it.start {
							a.cur++
						}
						if int(a.cur) >= len(rs) {
							free = append(free, a.reg)
						} else if int(rs[a.cur].from) > it.start {
							// Entered a live-range hole: release register while inactive.
							a.bound = rs[a.cur].from
							inactive = append(inactive, a)
							minInact = min(minInact, int(a.bound))
							free = append(free, a.reg)
						} else {
							a.bound = rs[a.cur].to
							active[kept] = a
							kept++
							minEnd = min(minEnd, int(a.bound))
						}
					} else {
						if kept != i {
							active[kept] = a
						}
						kept++
						minEnd = min(minEnd, e)
					}
				}
				active = active[:kept]
				free = append(free, dying[:nDying]...)
			}
			if len(inactive) > 0 && minInact <= it.start {
				kept := 0
				minInact = math.MaxInt
				for _, a := range inactive {
					if int(a.bound) > it.start {
						inactive[kept] = a
						kept++
						minInact = min(minInact, int(a.bound))
						continue
					}
					rs := sc.rangesOf(a.v.ID)
					for int(a.cur) < len(rs) && int(rs[a.cur].to) < it.start {
						a.cur++
					}
					if int(a.cur) >= len(rs) {
						continue
					}
					if int(rs[a.cur].from) <= it.start {
						if fi := slices.Index(free, a.reg); fi >= 0 {
							free = append(free[:fi], free[fi+1:]...)
						}
						a.bound = rs[a.cur].to
						active = append(active, a)
						minEnd = min(minEnd, int(a.bound))
					} else {
						a.bound = rs[a.cur].from
						inactive[kept] = a
						kept++
						minInact = min(minInact, int(a.bound))
					}
				}
				inactive = inactive[:kept]
			}
			var blocked, inactRegs uint32
			if len(inactive) > 0 {
				itEnd := int32(it.end)
				itRs := sc.rangesOf(it.v.ID)
				if itRs == nil {
					for _, ia := range inactive {
						inactRegs |= 1 << ia.reg
						if itEnd >= ia.bound {
							blocked |= 1 << ia.reg
						}
					}
				} else {
					for _, ia := range inactive {
						inactRegs |= 1 << ia.reg
						if itEnd >= ia.bound && rangesOverlap(sc.rangesOf(ia.v.ID)[ia.cur:], itRs) {
							blocked |= 1 << ia.reg
						}
					}
				}
			}
			r := roots[j]
			if it.v.ID < nf && (memOperand(it.v) || sc.carried != nil && rec[it.v.ID].mid != 0 && sc.carried[rec[it.v.ID].mid-1]) {
				// Only ever a memory operand: in its slot, with no register
				// -- its phi's and its argument's the same, their spill
				// class's, so that no edge moves it. Its accesses read it
				// where it is, as cheaply as from a register, and the
				// registers go to what is computed: given one, a heap's
				// base and length had cost a small loop its budget's
				// register, counted in memory at every back edge (asm_adler
				// 12% slower than with the heap read from its cell at each
				// access). So too a phi of a web its loop carries unread
				// (carriedWebs), whose slot, shared by the web, costs the
				// loop nothing.
				c.setLoc(it.v, loc{reg: -1, spill: 0})
				sc.placed(k, -1, r)
				spilled = append(spilled, it)
				continue
			}
			if c.localAMD64 && !float && len(free) == 0 && r < 0 {
				if it.start > scratchEnd && sc.localArithmetic(it, false) != nil {
					c.setLoc(it.v, loc{reg: int(scratchB), spill: -1})
					gave[j] = uint8(scratchB) + 1
					scratchEnd = it.end
					continue
				}
				if it.start > stackEnd {
					if last := sc.localArithmetic(it, true); last != nil {
						c.setLoc(it.v, loc{reg: int(regStack), spill: -1})
						gave[j] = uint8(regStack) + 1
						sc.lendStack(it, last, stackEnd)
						stackEnd = it.end
						continue
					}
				}
			}
			// A value unrelated to a phi pays its recorded cost in a slot.
			itSlot := int(rec[it.v.ID].cost)
			if it.v.Op == ssa.OpPhi || phiOf[it.v.ID] != nil {
				itSlot = inSlot(it.v)
			}
			spill := false
			if len(free) > 0 && it.v.ID < nf {
				if w := saves.across(it); w != 0 {
					spill = int64(itSlot) < w
					if spill && (it.v.Op == ssa.OpPhi || phiOf[it.v.ID] != nil) {
						spill = int64(itSlot+edgeStubs(it.v)) < w
					}
				}
			}
			if spill {
				// A free register costs more than a slot where the calls
				// the interval lives across save and restore it, each
				// turn of their loop, more often than its uses and its
				// definition would read and write the slot: a value read
				// before a loop and after it, held through the loop's
				// calls, had been stored and loaded back at each, as a
				// parameter's load in int_to_string_uncached, which
				// spilled whole costs nothing in its own slot
				// (homeSpills). If all real uses are local and before the
				// first saving call, split it now: keep a free register
				// through its last real use and write its slot once for
				// frame states, avoiding immediate store-reload pairs.
				ur := &rec[it.v.ID]
				if it.v.Op != ssa.OpLoadSlot && it.v.Op != ssa.OpConstCell && int(ur.real) > it.start && (saves.next >= len(saves.pos) || int(saves.pos[saves.next]) >= int(ur.real)) {
					if _, ok := splitCost(it.v, int(ur.real)+1); ok {
						i := -1
						for j := len(free) - 1; j >= 0; j-- {
							reg := free[j]
							if blocked&(1<<reg) != 0 {
								continue
							}
							if i < 0 {
								i = j
							}
							n := sc.waiting[k][reg]
							if r >= 0 && gm[r].end == int32(reg)+1 && gm[r].room > 0 {
								n--
							}
							if n <= 0 {
								i = j
								break
							}
						}
						if i >= 0 {
							reg := free[i]
							c.locs[it.v.ID], c.hasLoc[it.v.ID] = loc{reg: reg, spill: 0}, true
							gave[j] = uint8(reg) + 1
							c.used[k] |= 1 << reg
							sc.placed(k, reg, r)
							active = append(active, activeRange{it, reg, itSlot, int(ur.real), -1, int32(ur.real)})
							free = append(free[:i], free[i+1:]...)
							minEnd = min(minEnd, int(ur.real))
							spilled = append(spilled, it)
							continue
						}
					}
				}
				c.setLoc(it.v, loc{reg: -1, spill: 0})
				sc.placed(k, -1, r)
				spilled = append(spilled, it)
				continue
			}
			if len(free) > 0 {
				i := -1
				if r >= 0 || it.v.Op == ssa.OpPhi || phiOf[it.v.ID] != nil {
					i = sc.hinted(it, k, r, free, blocked)
				}
				if i < 0 {
					// Avoid registers held by other phis in the target
					// block of this value's phi, so a loop back-edge does
					// not form a parallel-move swap cycle.
					var avoid uint32
					if len(free) > 1 {
						if p := phiOf[it.v.ID]; p != nil {
							for _, op := range p.Block.Values {
								if op.Op != ssa.OpPhi {
									break
								}
								if op != p && isFloat(op) == float {
									if c.hasLoc[op.ID] {
										if pr := c.locs[op.ID].reg; pr >= 0 {
											avoid |= 1 << pr
										}
									} else if or := sc.root(op); or >= 0 && gm[or].end != 0 {
										avoid |= 1 << (gm[or].end - 1)
									}
								}
							}
						}
					}
					// The last freed, but one spoken for (spoken, for a
					// value with no hint): waited for by a group but its
					// own, whose register it is. Prefer genuinely free
					// registers over registers inside an inactive hole.
					firstUnblocked := -1
					fallback := -1
					holePick := -1
					for j := len(free) - 1; j >= 0; j-- {
						reg := free[j]
						if blocked&(1<<reg) != 0 {
							continue
						}
						if inactRegs&(1<<reg) != 0 {
							if holePick < 0 {
								holePick = j
							}
							continue
						}
						if firstUnblocked < 0 {
							firstUnblocked = j
						}
						n := sc.waiting[k][reg]
						if r >= 0 && gm[r].end == int32(reg)+1 && gm[r].room > 0 {
							n--
						}
						if n <= 0 {
							if avoid&(1<<reg) == 0 {
								i = j
								fallback = -1
								break
							}
							if fallback < 0 {
								fallback = j
							}
						}
					}
					if i < 0 {
						switch {
						case fallback >= 0:
							i = fallback
						case firstUnblocked >= 0:
							i = firstUnblocked
						default:
							i = holePick
						}
					}
				}
				if i >= 0 {
					reg := free[i]
					c.locs[it.v.ID], c.hasLoc[it.v.ID] = loc{reg: reg, spill: -1}, true
					gave[j] = uint8(reg) + 1
					c.used[k] |= 1 << reg
					sc.placed(k, reg, r)
					endPos, curIdx := sc.rangeInit(it, it.v)
					active = append(active, activeRange{it, reg, itSlot, it.end, curIdx, int32(endPos)})
					if it.v.ID >= nf {
						budgetEnd = max(budgetEnd, it.end)
					}
					free = append(free[:i], free[i+1:]...)
					minEnd = min(minEnd, endPos)
					continue
				}
			}
			// Spill the interval whose slot costs least for the register it
			// gives up, a budget loop's register among them, whose loop
			// then counts in memory: a load and a store at each back edge
			// (its cost, spent where its interval is made). Given up
			// before any other, as it had been, the budget went to memory
			// in a loop whose int32s took the seven general registers
			// amd64 allocates, its turn's chain of four cycles waiting on
			// the counter's six (microbench's loop_int32), where the
			// loop's bound, read once a turn, costs a load alone in a
			// slot, off the chain. What an interval costs in a slot is its
			// uses' and definition's weight (useRec's cost, inSlot), what it
			// gives up is the rest of it, from here to its end, each
			// position weighed as its block (run); the one of least cost
			// for what it frees is spilled, and of those alike, the one
			// ending last, as LLVM's linear scan weighed intervals, by their
			// uses' frequency over their length. Spilling whichever ended
			// last, as a linear scan of ends alone does, a value read every
			// turn of an inner loop had gone to a slot, stored and loaded
			// back each turn, beside values only exits and the code after
			// the loop read: in AWFY List's tail, with isShorterThan's loop
			// inlined, the second property read's cell address, which
			// ended at the loop's back edge with the caller's values that
			// only the loop's exits read, and lost the tie.
			//
			// An active interval whose uses but frame states' are all
			// behind -- each in its own block, no call between that saves
			// the registers -- is split rather than spilled, as a linear
			// scan that splits an interval at a use (Wimmer's) or gives it
			// a second chance does: it keeps its register from its
			// definition to its last such use, and its slot, written as it
			// is made, holds it for the frame states, which alone read it
			// after (exitView). It costs the slot's store, not its uses'
			// loads. Spilled whole, a value made in a loop's turn, read by
			// the next instruction and then by the turn's frame states
			// alone, long and cheap, had been stored and loaded straight
			// back each turn: in a BigInt's hash (microbench's
			// bigint64_fnv1a), the loop's read of the BigInt global.
			//
			// A budget loop's register competes only with values its loop
			// does not make: those made before it, which its turns read or
			// carry through. A value the loop makes -- a header's phi, or
			// one computed in a turn -- has its register before the budget
			// does, as before the budget had a cost: spilled, it is stored
			// and loaded back in the turn, on the turn's chain as the
			// counter in memory is, and its uses after the loop load it
			// too, where the budget's register costs nothing past the
			// loop. Weighed by cost alone, Octane zlib's asm.js loops,
			// short and with many int32s, had given the budget the
			// register of a phi or a turn's value in a third of its
			// compiles, each longer (up to 4%), the benchmark 5.8% slower
			// on Zen 2.
			//
			// A loop that makes calls of Go (budget's calls) takes the
			// register only where that costs its turns no load: every value
			// a block on its every turn reads (loopReads), made before it
			// or in it, has its register before the budget does (held),
			// and the budget counts in memory where they leave none. A
			// value read only on some turns -- beside a call of Go on them,
			// whose cost dwarfs a load -- weighs against it by cost. Its turn, long, with the
			// register stored back around each call, gains less from the
			// register than a turn of arithmetic alone, which keeps the
			// rule by cost (TestBudgetKeepsRegisterOverLoopBound). V8 has
			// no budget in a register; the rule is ours. Weighed by cost,
			// microbench's string_at_negative had its loop's bound, read
			// every turn, loaded from its slot each time for the budget's
			// register: 12% slower on a Ryzen 5 3600 at every placement,
			// though no slower on Zen 5.
			bk, bi := -1, -1
			if it.v.ID >= nf {
				bk = it.v.ID - nf
			}
			if it.start <= budgetEnd {
				for i, a := range active {
					if a.v.ID >= nf {
						bk, bi = a.v.ID-nf, i
					}
				}
			}
			held := func(x *interval) bool {
				if bk < 0 || x.v.ID >= nf {
					return false
				}
				if c.loopBudget(x.v.Block) == bk {
					return true
				}
				if !c.budgets[bk].calls {
					return false
				}
				if bk >= 64 {
					// Past the loops loopReads tells apart: every value.
					return true
				}
				if readBy == nil {
					readBy = c.loopReads(nf)
				}
				return readBy[x.v.ID]&(1<<bk) != 0
			}
			victim, split := it, false
			vi := -1
			// The ratios are compared as products, in floating point, which
			// no function's weights overflow, each rounded (not fused).
			vc, vr := float64(itSlot), float64(run[it.end+1]-run[it.start])
			if held(it) && blocked&(1<<active[bi].reg) == 0 {
				victim, vi = active[bi].interval, bi
				vc, vr = float64(active[bi].cost), float64(run[active[bi].end+1]-run[it.start])
			}
			for i, cur := range active {
				e := cur.end
				if blocked&(1<<cur.reg) != 0 || held(cur.interval) || (cur.v.ID < nf && c.locs[cur.v.ID].spill >= 0) {
					continue
				}
				ac, ar := float64(cur.cost), float64(run[e+1]-run[it.start])
				// Split or spilled, whichever costs less: spilled, a phi's
				// argument may share its phi's slot (inSlot).
				w, sp := splitCost(cur.v, it.start)
				if sp = sp && w < cur.cost; sp {
					ac = float64(w)
				}
				// Of those alike, a split first, whose register goes with
				// nothing loaded back -- no use but frame states' is
				// ahead of it -- then the one ending last: ending last,
				// a value the turn still read twice had been spilled
				// whole beside one only frame states read, at the same
				// cost for the length each gave up (a BigInt's
				// xorshift, register code's, its number unboxed).
				if d := float64(ac*vr) - float64(vc*ar); d < 0 || d == 0 && (sp && !split || sp == split && e > victim.end) {
					victim, vi, vc, vr, split = cur.interval, i, ac, ar, sp
				}
			}
			if victim.v.ID >= nf {
				// A budget loop's register to give up -- none free as the
				// loop begins, or one its body wants: a value live across
				// the loop that none of its code reads -- read before it
				// and after, its frame states alone in it -- gives up its
				// register instead, which costs the loop's turns nothing,
				// where counting in memory costs each a load and a store
				// (counterChain). A loop whose counter is an int32 had lost
				// its budget's register so, the caller's returned value and
				// a cell's value read before it in two registers the loop
				// never touched.
				if i := idleAcross(victim); i >= 0 && blocked&(1<<active[i].reg) == 0 {
					victim, vi, split = active[i].interval, i, false
				}
			}
			budget := victim.v.ID >= nf
			s := -1
			if !budget {
				// A budget's register given up takes no spill slot, which
				// another value's phi or argument may be hinted to.
				s = 0
			}
			reg := -1
			if victim == it {
				c.setLoc(it.v, loc{reg: -1, spill: s})
			} else {
				reg = c.locAt(victim.v).reg
				c.setLoc(it.v, loc{reg: reg, spill: -1})
				gave[j] = uint8(reg) + 1
				if split {
					c.setLoc(victim.v, loc{reg: reg, spill: s})
				} else {
					c.setLoc(victim.v, loc{reg: -1, spill: s})
				}
				endPos, curIdx := sc.rangeInit(it, it.v)
				active[vi] = activeRange{it, reg, itSlot, it.end, curIdx, int32(endPos)}
				if it.v.ID >= nf {
					budgetEnd = max(budgetEnd, it.end)
				}
				minEnd = min(minEnd, endPos)
			}
			sc.placed(k, reg, r)
			if !budget {
				spilled = append(spilled, victim)
			}
		}
		sc.spilled[k] = spilled
	}
}

// edgeWeights are allocate's weights of an edge by the loops holding both
// its ends: 16 to the power of them, up to three.
var edgeWeights = [4]int{1, 16, 256, 4096}

// startsLoop reports whether the i'th block laid out begins the code of a
// loop (of the first 64, loopMasks's): it is in a loop the block before
// it is not in. That block, not the loop's header, is the one aligned
// (amd64's Align): a loop's blocks laid out before its header -- the
// update of a for loop, a join on the way back -- end in the edge back
// to it, which had fallen into the header's padding, a jump over it, on
// every turn (microbench's array_for and prop_in: 6 and 7% slower than
// with no padding). Before the loop's first block only the ways into the
// loop pass the padding.
func (c *core) startsLoop(order []*ssa.Block, i int) bool {
	m := c.loopMasks()
	b := order[i]
	if i == 0 {
		return m[b.ID] != 0
	}
	return m[b.ID]&^m[order[i-1].ID] != 0
}

// emitOrder is the order the blocks are laid out in: the allocation's
// (layout), but the blocks seldom run (ssa.Block's Deferred) after all
// the others, as V8 lays out its deferred code, so that the code run
// often is as short as it can be. The allocation's order, which the
// registers' intervals are numbered by, is not changed: only where each
// block's code lies.
func (c *core) emitOrder() []*ssa.Block {
	n := 0
	for _, b := range c.order {
		if b.Deferred {
			n++
		}
	}
	if n == 0 {
		return c.order
	}
	out := make([]*ssa.Block, 0, len(c.order))
	for _, b := range c.order {
		if !b.Deferred {
			out = append(out, b)
		}
	}
	for _, b := range c.order {
		if b.Deferred {
			out = append(out, b)
		}
	}
	return out
}

// numBlocks bounds f's block IDs.
func numBlocks(f *ssa.Func) int {
	n := 0
	for _, b := range f.Blocks {
		n = max(n, b.ID+1)
	}
	return n
}

//go:noinline
func panicOutsideUse(x *ssa.Value) {
	panic(fmt.Sprintf("use of %v defined outside the function", x))
}

// allocate computes liveness and assigns locations by linear scan. Its
// tables are indexed by value and block ID: a compile at run time pays for
// every pass (BenchmarkJITCompile).
func (c *core) allocate() error {
	c.dropped = nil
	nv, nb := c.f.NumValues()+len(c.budgets), numBlocks(c.f)
	// Number positions: each block has a start, one position per value, and
	// an end; count bounds them. most bounds the phis' groups' members
	// (below).
	pos := c.ints(nv)
	for i := range pos {
		pos[i] = -1
	}
	start, end := c.ints(nb), c.ints(nb)
	// callIn is, by block ID, the position of the last call in it that
	// saves the registers it keeps (savingCall), or of a value whose
	// operation calls Go out of line (goesLive), or -1: a value read after
	// one is not split.
	callIn := c.ints(nb)
	// Intervals, by value ID (v nil until made): each from its definition
	// -- a phi's from its block's start -- to its last use, stretched over
	// every block where the value is live in or out. The uses are met once,
	// block by block: each stretches its value's interval to it, and one in
	// another block than its value's is noted (xuses) for the liveness,
	// a dataflow over the blocks of those values' persistent sets
	// (blockLiveness).
	// What the uses read and write of each value is in one record (rec):
	// its last use's position, its block, the head of its uses in other
	// blocks, and how a frame state's slot naming it is used. The records
	// and the intervals are begun as the positions are numbered.
	need := func(v *ssa.Value) bool { return hasResult(v) && !c.isLazy(v) }
	rec := c.useRecs(nv)
	iv := c.intervalList(nv)
	c.ivs = iv
	c.vpos, c.bstart = pos, start
	c.mapNotes, c.mapsMade, c.wantedRef = nil, 0, nil
	c.usesAt, c.cs.maps.uses = nil, c.cs.maps.uses[:0]
	c.keepIvs, c.mapBlock = nil, 0
	count, most := 0, 0
	inOrder := c.bools(nb)
	wantHome := c.f.ParamsHome && c.f.Kinds == nil && !c.f.GenEntry && c.f.Params > 2
	var spillHomesBuf [16]*ssa.Value
	spillHomes := spillHomesBuf[:0]
	for _, b := range c.order {
		inOrder[b.ID] = true
		start[b.ID] = count
		callIn[b.ID] = -1
		count++
		for _, v := range b.Values {
			p := count
			pos[v.ID] = p
			count++
			if savingCall(v) || goesLive(v) {
				// A value read past one is not split: a split value's
				// register is saved by no call.
				callIn[b.ID] = p
			}
			if v.Op == ssa.OpPhi {
				most += 1 + len(v.Args)
				p = start[v.Block.ID]
			} else if v.Op == ssa.OpConstCell || pointerGuard(v.Op) && c.entryPointer(v) || v.Op == ssa.OpToInt32 && c.intOther[v.ID] == 0 {
				spillHomes = append(spillHomes, v)
			} else if wantHome && v.Op == ssa.OpLoadSlot && v.Aux >= 2 && v.Aux < c.f.Params && !c.captured(v.Aux) && !c.isLazy(v) && c.useFlags[v.ID]&otherSlot == 0 && !isFloat(v) {
				spillHomes = append(spillHomes, v)
			}
			r := &rec[v.ID]
			r.def = -1
			if need(v) {
				iv[v.ID] = interval{v: v, start: p, end: p}
				r.end, r.def, r.real, r.start = int32(p), int32(b.ID)+1, int32(p), int32(p)
			}
			if bigKept(v) != nil || c.isLazy(v) || remat(v) {
				r.slot = slotMade
			}
			if isFloat(v) {
				r.slot |= slotFloat
			}
		}
		end[b.ID] = count // endPos
		c.places = count + 1
		count++
	}
	// xuses are the uses in another block than their value's, a block once
	// for each value in a row: each's next is 1 plus the index of the one
	// before it of its value, or 0, from its record's xhead.
	xuses := c.xuseList()
	var cur *ssa.Block
	// refused says the uses being met are a call of Go's state's, which
	// only its refusal reads (below): they leave a record's hot as it is.
	// inState says they are a frame state's, which leave its real as it is
	// (useRec's); lastCall is the position of the last call in cur met
	// that saves the registers it keeps, or -1; again says they are a
	// call's that may read them again after Go has had the registers
	// (callsAgain), as its state's are; own is the position of the first
	// of the values whose state they are, the guards of one instruction,
	// or -1.
	refused, inState, again, lastCall, own := false, false, false, -1, -1
	use := func(x *ssa.Value, p int) {
		r := &rec[x.ID]
		if r.def <= 0 {
			if r.def == 0 && need(x) {
				// Only a value defined outside the function has none.
				panicOutsideUse(x)
			}
			return
		}
		r.end = max(r.end, int32(p))
		if !refused {
			r.hot = max(r.hot, int32(p))
		}
		if inState {
			if r.def == int32(cur.ID)+1 && own >= 0 && int(r.start) >= own {
				// Its own instruction's state, read as it is made.
				r.slot |= slotFar
			}
		} else {
			r.real = max(r.real, int32(p))
			// The call before p: before the value at p, or any in cur
			// for its end's -- a branch's, an edge's.
			lc := lastCall
			if p == end[cur.ID] {
				lc = callIn[cur.ID]
			}
			if r.def != int32(cur.ID)+1 || again || lc >= 0 && lc > int(r.start) {
				r.slot |= slotFar
			}
		}
		if r.def != int32(cur.ID)+1 {
			bid := int32(cur.ID)
			if h := r.xhead; h == 0 || xuses[h-1].bid != bid {
				xuses = append(xuses, xuse{bid: bid, next: h, at: int32(p)})
				r.xhead = int32(len(xuses))
			} else {
				xuses[h-1].at = max(xuses[h-1].at, int32(p))
			}
		}
	}
	// useState uses what state s reads at position at. moved, if not nil,
	// is the loop header whose state a back edge's poll reads after the
	// edge's phi moves (edge): the header's phis it names are then in their
	// locations, written by the moves, not read at the edge's end, so they
	// are not used there. Used there, each phi had lived to the end of the
	// loop's last block, beside the argument the edge moves into it: in
	// AWFY List's isShorterThan, four phis and the three values the body
	// made took the seven registers, and the eighth, a property's cell
	// address, went to a spill slot, stored and loaded back each time round.
	useState := func(s *ssa.FrameState, at int, moved *ssa.Block) {
		if s == nil {
			return
		}
		inState = true
		add := func(x *ssa.Value) {
			if moved == nil || x.Op != ssa.OpPhi || x.Block != moved {
				use(x, at)
			}
		}
		for _, v := range s.All() {
			c.steps++
			if moved == nil {
				if rec[v.ID].slot&slotMade == 0 {
					// Neither a BigInt's box nor made where needed: the
					// value itself.
					use(v, at)
					continue
				}
			}
			if x := bigKept(v); x != nil {
				// Its exits make it of the BigInt it boxes (exitBig / bigRebox).
				add(x)
				continue
			}
			if c.isLazy(v) || remat(v) {
				if x := i32Boxed(v); x != nil {
					// A box of an int32's conversion, made of the int32.
					add(x)
					continue
				}
				for _, a := range stateOperands(v) {
					add(a)
				}
				continue
			}
			add(v)
		}
		inState = false
	}
	// laterState is useState for a state with no moved header, put off to
	// the end of its block (useStates): the states of a block share their
	// slots' nodes, which useStates meets once each, every value as the
	// states that name it ask -- at the last of their positions, the last
	// of those Go does not refuse, and the first of their instructions'
	// own -- where a function of n values live at once and an exit at
	// each of its instructions had been read n² times. A use does the same
	// in any order, but for the uses in other blocks it lists, which are
	// listed by block, as the block's are.
	var later []laterUse
	if c.ws != nil {
		later = c.ws.laterUses[:0]
	}
	laterState := func(s *ssa.FrameState, at int) {
		if s != nil {
			if root, _ := s.Tree(); root != nil {
				later = append(later, laterUse{s, int32(at), int32(own), refused})
			}
		}
	}
	var asks []stateAsk
	var roots []*ssa.FrameState
	var uniqNodes []*ssa.SlotNode
	if c.ws != nil {
		roots = c.ws.states[:0]
		uniqNodes = c.ws.slotNodes[:0]
	}
	mark := int32(0)
	ask := func(id int, end, hot, own int32) {
		a := &asks[id]
		if a.mark != mark {
			*a = stateAsk{mark: mark, end: -1, hot: -1, own: math.MaxInt32}
		}
		a.end, a.hot, a.own = max(a.end, end), max(a.hot, hot), min(a.own, own)
	}
	// useAsk is use, in a state, of x as a asks.
	var curDef int32
	useAsk := func(x *ssa.Value, a *stateAsk) {
		r := &rec[x.ID]
		if r.def <= 0 {
			if r.def == 0 && need(x) {
				panicOutsideUse(x)
			}
			return
		}
		r.end = max(r.end, a.end)
		if a.hot >= 0 {
			r.hot = max(r.hot, a.hot)
		}
		if r.def == curDef {
			if a.own != math.MaxInt32 && r.start >= a.own {
				// Its own instruction's state, read as it is made.
				r.slot |= slotFar
			}
			return
		}
		bid := int32(cur.ID)
		if h := r.xhead; h == 0 || xuses[h-1].bid != bid {
			xuses = append(xuses, xuse{bid: bid, next: h, at: a.end})
			r.xhead = int32(len(xuses))
		} else {
			xuses[h-1].at = max(xuses[h-1].at, a.end)
		}
	}
	useLeaf := func(nd *ssa.SlotNode, a *stateAsk) {
		c.steps++
		aEnd, aHot, aOwn := a.end, a.hot, a.own
		bid := int32(cur.ID)
		for _, v := range nd.Vals() {
			r := &rec[v.ID]
			if r.slot&slotMade == 0 {
				if r.def > 0 {
					if aEnd > r.end {
						r.end = aEnd
					}
					if aHot > r.hot {
						r.hot = aHot
					}
					if r.def == curDef {
						if aOwn != math.MaxInt32 && r.start >= aOwn {
							r.slot |= slotFar
						}
					} else if h := r.xhead; h == 0 || xuses[h-1].bid != bid {
						xuses = append(xuses, xuse{bid: bid, next: h, at: aEnd})
						r.xhead = int32(len(xuses))
					} else if aEnd > xuses[h-1].at {
						xuses[h-1].at = aEnd
					}
				} else if r.def == 0 && need(v) {
					panicOutsideUse(v)
				}
				continue
			}
			if x := bigKept(v); x != nil {
				useAsk(x, a)
				continue
			}
			if c.isLazy(v) || remat(v) {
				if x := i32Boxed(v); x != nil {
					useAsk(x, a)
					continue
				}
				for _, x := range stateOperands(v) {
					useAsk(x, a)
				}
				continue
			}
			useAsk(v, a)
		}
	}
	useStates := func() {
		if len(later) == 0 {
			return
		}
		if asks == nil {
			asks = c.stateAsks(c.f.NumSlotNodes())
		}
		mark++
		curDef = int32(cur.ID) + 1
		uniqNodes = uniqNodes[:0]
		maxH := 0
		for _, u := range later {
			root, h := u.s.Tree()
			if h > maxH {
				maxH = h
			}
			hot, own := u.at, u.own
			if u.refused {
				hot = -1
			}
			if own < 0 {
				own = math.MaxInt32
			}
			a := &asks[root.ID()]
			if a.mark != mark {
				*a = stateAsk{mark: mark, end: u.at, hot: hot, own: own}
				uniqNodes = append(uniqNodes, root)
			} else {
				a.end, a.hot, a.own = max(a.end, u.at), max(a.hot, hot), min(a.own, own)
			}
		}
		if maxH == 0 {
			later = later[:0]
			for _, nd := range uniqNodes {
				useLeaf(nd, &asks[nd.ID()])
			}
			return
		}
		roots = roots[:0]
		for _, u := range later {
			roots = append(roots, u.s)
		}
		later = later[:0]
		c.slotWalker().Walk(c.f, roots, func(nd *ssa.SlotNode, h, base int) {
			a := &asks[nd.ID()]
			if h > 0 {
				c.steps++
				for _, kid := range nd.Kids() {
					ask(kid.ID(), a.end, a.hot, a.own)
				}
				return
			}
			useLeaf(nd, a)
		})
	}
	// A phi's arguments are used at its block's predecessors' ends, as its
	// block is met: the phis are walked in order, each argument read once,
	// and what the groups (below) take of them noted as they are -- the
	// first phi of each argument (phiOf), the phis and their arguments
	// that have intervals numbered as members (mem, and each's record's
	// mid), each member's heaviest edge (mw), and the pairs of a phi and
	// an argument of one class, which may be joined.
	phiOf := c.valueList(nv)
	var masks valueSet
	weight := func(b *ssa.Block, i int) int {
		if masks == nil {
			masks = c.loopMasks()
		}
		return edgeWeights[min(bits.OnesCount64(masks[b.ID]&masks[b.Preds[i].ID]), 3)]
	}
	// run is, by position plus 1, how often the positions up to it run
	// (each its block's weight, bw below), from 0: the scan weighs what
	// spilling an interval gives up by it.
	run := c.words(count + 1)
	// spend adds w to what x costs in a spill slot (useRec's cost).
	spend := func(x *ssa.Value, w int32) {
		r := &rec[x.ID]
		r.cost = int32(min(int64(r.cost)+int64(w), math.MaxInt32))
	}
	mem, pairs := c.int32s(most)[:0], c.int32s(2 * most)[:0]
	pairD := c.bytes(most)[:0]
	gm := c.groupMembers(most)
	member := func(r *useRec, id int) int32 {
		if r.mid == 0 && r.def > 0 {
			mem = append(mem, int32(id))
			r.mid = int32(len(mem))
		}
		return r.mid - 1
	}
	// Of a block with phis, each predecessor's end -- -1 for one not laid
	// out -- and its edge's weight and depth class, found once for all its phis.
	var predEndBuf, predWBuf [16]int32
	var predDBuf [16]byte
	predEnd, predW, predD := predEndBuf[:0], predWBuf[:0], predDBuf[:0]
	// kv are the values the calls' saves and the keep cells' coloring
	// look at -- the calls, the keeps, the BigInts' boxes, the cells'
	// addresses, the phis of sources -- in order, met with the uses.
	var callCellLive []bool
	kv := c.keepList()
	c.heldCells = c.heldCells[:0]
	c.srcUses = c.srcUses[:0]
	keeps := c.f.Keeps != 0
	for _, b := range c.order {
		cur = b
		if masks == nil {
			masks = c.loopMasks()
		}
		// How often b runs, against the function's entry, as weight's edges;
		// and so each of its positions, summed into run.
		bw := int32(edgeWeights[min(bits.OnesCount64(masks[b.ID]), 3)])
		for p := start[b.ID]; p <= end[b.ID]; p++ {
			run[p+1] = run[p] + uint64(bw)
		}
		if len(b.Values) != 0 && b.Values[0].Op == ssa.OpPhi {
			predEnd, predW, predD = predEnd[:0], predW[:0], predD[:0]
			for _, p := range b.Preds {
				e := int32(-1)
				if inOrder[p.ID] {
					e = int32(end[p.ID])
				}
				d := min(bits.OnesCount64(masks[b.ID]&masks[p.ID]), 3)
				predEnd, predW, predD = append(predEnd, e), append(predW, int32(edgeWeights[d])), append(predD, byte(d))
			}
		}
		for _, v := range b.Values {
			if v.Op != ssa.OpPhi {
				break
			}
			if v.Type == ssa.Source {
				kv = append(kv, v)
				if c.isLazy(v) {
					continue // nothing reads it (deadSources)
				}
			}
			mv := member(&rec[v.ID], v.ID)
			for i, a := range v.Args {
				if wantHome && a.Op == ssa.OpLoadSlot {
					// Taken by a phi: its spill slot may be the phi's.
					c.useFlags[a.ID] |= otherSlot
				}
				if e := predEnd[i]; e >= 0 {
					cur = b.Preds[i]
					use(a, int(e))
					if a != v {
						// The edge's move reads the argument and writes
						// the phi; a phi that is its own argument there,
						// a value the loop does not change, moves nothing.
						spend(a, predW[i])
						spend(v, predW[i])
					}
				}
				ma := int32(-1)
				if a.ID < nv {
					ma = member(&rec[a.ID], a.ID)
				}
				w := predW[i]
				if a != v && (phiOf[a.ID] == nil || (ma >= 0 && w > gm[ma].weight)) {
					phiOf[a.ID] = v
				}
				if mv >= 0 {
					gm[mv].weight = max(gm[mv].weight, w)
				}
				if ma < 0 {
					continue
				}
				gm[ma].weight = max(gm[ma].weight, w)
				// Repeated inputs still contribute each edge's uses and cost,
				// but a pair need only be joined once: its classes only grow.
				// Until the groups are filled, off remembers the last phi
				// paired with this member, plus one.
				if a != v && mv >= 0 && isFloat(a) == isFloat(v) && gm[ma].off != mv+1 {
					gm[ma].off = mv + 1
					pairs = append(pairs, mv, ma)
					pairD = append(pairD, predD[i])
				}
			}
		}
		cur, lastCall = b, -1
		// first is the position of the first value of the instruction
		// whose guards are being met, which share its state.
		first := -1
		for i, v := range b.Values {
			switch v.Op {
			case ssa.OpPhi:
				continue // phi arguments are used at their predecessors' ends
			case ssa.OpBoxObject:
				kv = append(kv, v)
				if keeps {
					for _, a := range v.Args {
						if trackedSource(a) {
							c.srcUses = c.appendValue(c.appendValue(c.srcUses, v), a)
						}
					}
				}
				continue // made only at a state, which uses its operands there
			case ssa.OpCall, ssa.OpKeep, ssa.OpBigBox, ssa.OpNewTarget, ssa.OpCallCell, ssa.OpBigCell, ssa.OpMathCall, ssa.OpJoinCheck:
				kv = append(kv, v)
				if v.Op == ssa.OpCallCell && c.isLazy(v) {
					if w := v.Args[0]; w.ID < nv {
						if callCellLive == nil {
							callCellLive = c.bools(nv)
						}
						callCellLive[w.ID] = true
					}
				}
			case ssa.OpElemCell, ssa.OpPropCell, ssa.OpCursorCell, ssa.OpUpvalueCell:
				if c.f.Keeps != 0 && keepHeld(v) {
					c.heldCells = c.appendValue(c.heldCells, v)
				}
				if goesLive(v) {
					kv = append(kv, v)
				}
			default:
				if goesLive(v) {
					kv = append(kv, v)
				}
			}
			// A fused value is computed at its block's branch (findFused):
			// what it reads is used there.
			p, fused := pos[v.ID], c.isFused(v)
			if first < 0 {
				first = p
			}
			if fused {
				p = end[b.ID]
			}
			spend(v, bw)
			again = callsAgain(v)
			// A call whose pool Go fills is made again from its start, its
			// operands read again after Go had the registers: they live
			// across it, saved and restored (saves). Its state names them
			// where they are its frame's slots; a register program's
			// literal's elements are in scratch slots no state names, and a string element's words,
			// in registers, had been what Go's call left there.
			pa := p
			// So do the operands of a routine that reads them after script.
			if !fused && (ssa.RefillsPools(v) || ssa.ReadsAfterScript(v)) {
				pa = p + 1
			}
			args := v.Args
			if v.Op == ssa.OpKept && len(args) > 0 && isKeepCell(args[0]) {
				args = args[1:]
			}
			isJoinCheck := v.Op == ssa.OpJoinCheck
			for ai, a := range args {
				if keeps {
					if trackedSource(a) {
						c.srcUses = c.appendValue(c.appendValue(c.srcUses, v), a)
					}
					if isJoinCheck && a.Shadow != nil && trackedSource(a.Shadow) {
						// The check reads it from there (joinCheck).
						c.srcUses = c.appendValue(c.appendValue(c.srcUses, v), a.Shadow)
					}
				}
				// A property store's trailing cells keep their sources
				// live (srcUses above). Like a join's keep cell, they
				// need no register for the address of a fixed slot.
				if (isJoinCheck && ai&1 == 1 || v.Op == ssa.OpPropWrite && ai >= 2) && isKeepCell(a) {
					continue
				}
				use(a, pa)
				spend(a, bw)
				if a.Op == ssa.OpBoxF64 || a.Op == ssa.OpBoxBool {
					// An operation may make a box again of its operand
					// (remat) rather than read its word. A frame state naming
					// the box keeps the operand too, but a captured local's
					// value is in no state, and its register had gone to
					// another's: a Go call's argument was what that held.
					use(a.Args[0], pa)
					spend(a.Args[0], bw)
					if x := i32Boxed(a); x != nil {
						// A box of an int32's conversion is made of the
						// int32 (materialize).
						use(x, pa)
						spend(x, bw)
					}
				}
				if isJoinCheck && a.Shadow != nil && !isKeepCell(a.Shadow) {
					// The check reads the cell its operand came from
					// (joinCheck).
					use(a.Shadow, pa)
					spend(a.Shadow, bw)
				}
			}
			again = false
			if savingCall(v) || goesLive(v) {
				lastCall = p
			}
			at := p
			if callsAgain(v) {
				// A call of Go that Go refuses exits after it, Go having
				// taken the registers: what its state reads lives across
				// it, saved and restored (saves). So does a call whose
				// pool Go fills, made again from its start: its operands
				// are in its state.
				at++
			}
			if lo := v.LeftOut(); lo != nil {
				// A call made with its inlined frame left out writes the
				// state it describes itself by (ssa.Value's LeftOut) before
				// it calls: its values are used there too.
				laterState(lo, p)
			}
			if !fused && i+1 < len(b.Values) && b.Values[i+1].State == v.State {
				// The guards of one instruction share its state: what it
				// reads is used at the last of them, which subsumes the
				// others, as they are in one block.
				continue
			}
			refused, own = at != p && v.Calls()[0].Go != 0, first
			laterState(v.State, at)
			refused, own, first = false, -1, -1
		}
		if b.Control != nil {
			if c.isLazy(b.Control) {
				for _, a := range b.Control.Args {
					use(a, end[b.ID])
					spend(a, bw)
				}
				if x := i32Boxed(b.Control); x != nil {
					// A return of an int32's number, made of the int32.
					use(x, end[b.ID])
					spend(x, bw)
				}
			} else {
				use(b.Control, end[b.ID])
				spend(b.Control, bw)
			}
		}
		laterState(b.State, end[b.ID])
		if b.LoopHeader {
			laterState(b.Header, start[b.ID])
		}
		for _, s := range b.Succs {
			if !s.LoopHeader {
				continue
			}
			for i, p := range s.Preds {
				if p != b {
					continue
				}
				if s.Backedge[i] {
					// A poll on this edge exits to the header's state,
					// after the moves.
					useState(s.Header, end[b.ID], s)
				}
			}
		}
		useStates()
	}
	clear(later[:cap(later)])
	clear(roots[:cap(roots)])
	clear(uniqNodes[:cap(uniqNodes)])
	if c.ws != nil {
		c.ws.laterUses = later[:0]
		c.ws.states = roots[:0]
		c.ws.slotNodes = uniqNodes[:0]
	}
	c.keepXuses(xuses)
	c.lap(PhaseUses)
	// Block-level liveness, so that values live around a loop stay live for
	// all of it: a value is live into each block from which a use of it in
	// another block than its own is reached without passing its own, and
	// out of each predecessor of such a block (blockLiveness), and its
	// interval is stretched over each.
	//
	// Each value's interval is then made, and counted by its start for the
	// sort (below): first, n and floats.
	lo, hi, live := c.blockLiveness(rec, xuses, inOrder, start, end, nb)
	first := c.ints(count + 1)
	n, floats, words := 0, 0, 0
	for id := range rec {
		r := &rec[id]
		if r.def <= 0 {
			continue
		}
		it := &iv[id]
		it.end = int(r.end)
		if lo[id] >= 0 {
			it.start, it.end = min(it.start, lo[id]), max(it.end, hi[id])
		}
		if it.v.Op == ssa.OpKeep && it.end == it.start && r.xhead == 0 {
			// Nothing reads the keep cell's address from a register:
			// keepStore writes keep cell k and skips cellAddr, and every
			// consumer reads the cell directly.
			it.v = nil
			r.def = -1
			continue
		}
		first[it.start+1]++
		n++
		if it.v.Type == ssa.Tagged || it.v.Type == ssa.Ptr {
			words++
		}
		if r.slot&slotFloat != 0 {
			floats++
		}
	}
	// What the loops' polls let Go write into the frame (findRehomes), of
	// what is live into their headers.
	c.findRehomes(live, iv)
	c.lap(PhaseLiveness)
	// Each budget loop's register, from the first start to the last end
	// of its blocks laid out: a walk of the loop's own blocks, not of the
	// function's (a function's every block had been walked for a loop of
	// a few).
	for k, bu := range c.budgets {
		it := &iv[bu.v.ID]
		*it = interval{v: bu.v, start: start[bu.header.ID], end: start[bu.header.ID]}
		c.steps += len(bu.body)
		for _, b := range bu.body {
			it.start, it.end = min(it.start, start[b.ID]), max(it.end, end[b.ID])
		}
		// What the budget costs counted in memory (useRec's cost): each of
		// its back edges' polls loads the counter and stores it back, and
		// the store is forwarded to the next turn's load, on the turn's
		// chain, which findBudgets found shorter than the counter's
		// (counterChain) -- a load, a store and the wait, weighed as
		// three of the edge's accesses -- so that the scan gives up its
		// register only where a value of the loop costs more in a slot.
		h := bu.header
		for i, p := range h.Preds {
			if h.Backedge[i] && c.loopBudget(p) == k {
				spend(bu.v, int32(3*weight(h, i)))
			}
		}
	}
	for _, bu := range c.budgets {
		first[iv[bu.v.ID].start+1]++
		n++
	}
	// By start, then value ID: a counting sort over the positions, the
	// intervals counted as they were made, taken in ID order.
	for p, sum := 1, 0; p < len(first); p++ {
		sum += first[p]
		first[p] = sum
	}
	all := c.intervalRefs(nv)[:n]
	for i := range iv {
		if it := &iv[i]; it.v != nil {
			all[first[it.start]] = it
			first[it.start]++
		}
	}
	c.lap(PhaseIntervals)
	// A phi and its arguments are given one register where they can be, as
	// a linear scan's hints have it: the phi the register of an argument
	// that is free when the phi begins, an argument the phi's if free when
	// it begins. An edge's phi moves (phiMoves) are then no moves at all:
	// given whichever register came free last, a fifth of a function's
	// code had been the moves at its edges. phiOf is, by value ID, a phi
	// the value is an argument of, or nil (made with the uses, above).
	// weight is how often an edge into b, from its i'th predecessor, runs
	// against the function's entry: 16 to the power of the loops (at most
	// three) holding both its ends, a move on an inner loop's edge running
	// many times one before it does.
	// Beyond those hints, a phi and its arguments are coalesced into one
	// group where none of their intervals meet, so that a value carried
	// round a loop through several phis -- a loop whose body has an edge
	// of its own into the header, as a try statement's has -- keeps one
	// register through all of them: given each its neighbour's, a phi in
	// a block laid out before the header took the register of a header
	// phi of another variable, and the loop-carried value went through a
	// chain of moves, one an edge (try_catch's sum: three). The groups are
	// made before the scan, from the intervals, and the scan alone uses
	// them: a second scan with them, kept where its edges moved less, had
	// been a compile's allocation again. The groups' members are the phis
	// and their arguments, numbered from 0 in mem (value IDs) as the phis
	// are met with the uses (most bounds them); a record's mid is 1 plus
	// its value's number, or 0 for a value of no group, which the groups'
	// tables leave out. Of members: me is the end of its interval; group is 1 plus its
	// group's root, or 0 for a root; mw is the weight of the heaviest edge
	// the member is a phi or an argument at. Of roots: hs and he are the
	// first start and the last end of the group's members' intervals; its
	// members are gn words of the pool from goff -- room for gcap -- each a
	// member's start, shifted 32 bits, and its number, in order of start
	// (a member's own interval meets none of its group's others, and none
	// shares a start): a member's interval is checked against a group by a
	// binary search, not against each member, and joins it by a copy.
	// The members' tables are filled from their intervals, and the pairs
	// listed with the uses kept where the two's own intervals do not meet,
	// in the order met, which is the order they are joined in.
	pool := c.groupPool(2 * most)
	for i, id := range mem {
		it := &iv[id]
		gm[i].end, gm[i].start, gm[i].last = int32(it.end), int32(it.start), int32(it.end)
		gm[i].off, gm[i].n, gm[i].room = int32(2*i), 1, 2
		pool[2*i] = uint64(it.start)<<32 | uint64(i)
	}
	ranges, rref, hasHoles := c.buildLiveRanges(live, rec, iv, start, end, c.f.NumValues())
	// The spill classes (spillClasses) are made of every pair, the groups
	// of those whose intervals do not meet; the classes of a pair's
	// component only once one of its values is spilled.
	sclass := c.newSpillClasses(rec, iv, pos, start, xuses, live, mem, pairs)
	nm := len(mem)
	gm = gm[:nm]
	// The groups' tables and what the hints and the scan read of them,
	// in the core (scanState), with the methods that read them: the scan,
	// a function of its own (scan), keeps its state off this function's
	// frame, which is past 4 KB (TestScanFrame).
	sc := &c.scanSt
	*sc = scanState{c: c, gm: gm, pool: pool, rec: rec, phiOf: phiOf, inOrder: inOrder, iv: iv, ranges: ranges, rref: rref, hasHoles: hasHoles}
	// touches reports whether member x's interval ends where member w's
	// begins, at w's definition, which reads x as an operand whose register
	// its result may take (reusableOperands): the scan frees a dying
	// operand's register at its result's start, so the two may share one,
	// as V8 bundles a phi with an input used at start
	// (LiveRangeBundle::TryAddRange). Checked as closed intervals, a phi
	// and the input made of it at its last use had met at that one
	// position and stayed in groups apart, a move on the loop's edge
	// wherever the hints did not give them one register anyway: of the
	// micro-benchmarks' 542 moves on edges inside loops, 84.
	touches := func(x, w uint32) bool {
		return gm[x].end == gm[w].start && slices.Contains(c.reusableOperands(iv[mem[w]].v), iv[mem[x]].v)
	}
	kept := pairs[:0]
	keptD := pairD[:0]
	var depthCount [4]int
	for p := 0; p < len(pairs); p += 2 {
		if mv, ma := pairs[p], pairs[p+1]; !sc.intervalsOverlap(int(mem[mv]), int(mem[ma])) || touches(uint32(mv), uint32(ma)) || touches(uint32(ma), uint32(mv)) {
			kept = append(kept, mv, ma)
			d := pairD[p/2]
			keptD = append(keptD, d)
			depthCount[3-d]++
		}
	}
	pairs = kept
	sc.carried = c.carriedWebs(sc)
	// Coalesce deepest-loop edges first (lsra's counting sort by weight class)
	// so inner-loop backedges claim their phi group before outer/entry edges.
	nonEmpty := 0
	for _, n := range depthCount {
		if n > 0 {
			nonEmpty++
		}
	}
	if nonEmpty > 1 {
		var off [4]int
		for i := 1; i < 4; i++ {
			off[i] = off[i-1] + depthCount[i-1]
		}
		sorted := c.int32s(len(pairs))
		for p := 0; p < len(pairs); p += 2 {
			b := 3 - keptD[p/2]
			dst := 2 * off[b]
			sorted[dst], sorted[dst+1] = pairs[p], pairs[p+1]
			off[b]++
		}
		pairs = sorted
	}
	var groupHole []bool
	if hasHoles {
		groupHole = c.bools(nm)
		for i := range nm {
			groupHole[i] = rref[mem[i]].n >= 2
		}
	}
	// overlap reports whether a member of group rb meets one of group ra,
	// but where one touches the other (touches): the member of ra that
	// begins where w ends, its operand, leaves the one before it to meet
	// w.
	overlap := func(ra, rb int) bool {
		if !hasHoles || (!groupHole[ra] && !groupHole[rb]) {
			in := sc.members(ra)
			for _, w := range sc.members(rb) {
				s, e := w>>32, uint64(gm[uint32(w)].end)
				i, _ := slices.BinarySearch(in, e<<32|math.MaxUint32)
				if i > 0 && touches(uint32(w), uint32(in[i-1])) {
					i--
				}
				if i > 0 && uint64(gm[uint32(in[i-1])].end) >= s && !touches(uint32(in[i-1]), uint32(w)) {
					return true
				}
			}
			return false
		}
		// Keep the hole-free group (if any) on the binary-searched side so its
		// member ends are strictly increasing and the loop can break early.
		if groupHole[ra] && !groupHole[rb] {
			ra, rb = rb, ra
		}
		in := sc.members(ra)
		mono := !groupHole[ra]
		for _, wb := range sc.members(rb) {
			mb := uint32(wb)
			sb, eb := wb>>32, uint64(gm[mb].end)
			idb := int(mem[mb])
			i, _ := slices.BinarySearch(in, eb<<32|math.MaxUint32)
			for j := i - 1; j >= 0; j-- {
				ma := uint32(in[j])
				if uint64(gm[ma].end) < sb {
					if mono {
						break
					}
					continue
				}
				if !touches(ma, mb) && !touches(mb, ma) && sc.intervalsOverlap(int(mem[ma]), idb) {
					return true
				}
			}
		}
		return false
	}
	// Each pair's groups are joined if no member of one meets a member of
	// the other: none where their spans are apart; else if the groups'
	// members meet nowhere (overlap) -- and not if the two groups' pairs of
	// members are more than 4096, as a check of the pairs had been bounded.
	// The smaller group's members join the larger's, each pointed at its
	// new root, the two arrays merged in order of start, from their ends.
	for p := 0; p < len(pairs); p += 2 {
		rx, ry := sc.find(int(pairs[p])), sc.find(int(pairs[p+1]))
		if rx == ry {
			continue
		}
		if gm[rx].n < gm[ry].n {
			rx, ry = ry, rx
		}
		if gm[rx].start <= gm[ry].last && gm[ry].start <= gm[rx].last && (int(gm[rx].n)*int(gm[ry].n) > 4096 || overlap(rx, ry)) {
			continue
		}
		from := sc.members(ry)
		for _, w := range from {
			gm[uint32(w)].group = int32(rx) + 1
		}
		na, nb := int(gm[rx].n), len(from)
		if na+nb > int(gm[rx].room) {
			// Room twice what it now holds, at the sc.pool's end.
			at := len(sc.pool)
			need := 2 * (na + nb)
			if at+need > cap(sc.pool) {
				// Once, room for every relocation to come: each group's
				// room at least doubles at each, so that all of them
				// append at most four times the members.
				sc.pool = slices.Grow(sc.pool, max(need, 4*nm))
			}
			sc.pool = sc.pool[:at+need]
			copy(sc.pool[at:], sc.members(rx))
			gm[rx].off, gm[rx].room = int32(at), int32(need)
		}
		to := sc.pool[gm[rx].off:][:na+nb]
		for i, j, k := na-1, nb-1, na+nb-1; j >= 0; k-- {
			if i >= 0 && to[i] > from[j] {
				to[k], i = to[i], i-1
			} else {
				to[k], j = from[j], j-1
			}
		}
		gm[rx].n = int32(na + nb)
		gm[rx].start, gm[rx].last = min(gm[rx].start, gm[ry].start), max(gm[rx].last, gm[ry].last)
		if hasHoles && groupHole[ry] {
			groupHole[rx] = true
		}
	}
	c.keepGroupPool(sc.pool)
	// A group's register is waited for while members of it are still to
	// come; sc.wait is, by class and register, a list of the groups that
	// sc.wait for it, linked through sc.wnext (1 plus the next root, 0 at the
	// end; heads 1 plus a root), those done unlinked as they are met. A
	// register is spoken for (spoken), to a value of start s and end e,
	// where another group waits for it: the first member of a group does
	// not take it for the group (two groups sc.waiting for one register, the
	// second to come had found it taken and gone through moves at every
	// edge: array_for_of's iterator, round its loop, two), nor does a
	// value with no hint where it is free. A value's hint passes over it
	// only where the group's member that would find it taken, still to
	// come, begins in s..e, and the group's edges weigh more than the
	// hint's (gw, weight): a hint given up for any group sc.waiting -- or any
	// whose member would find the register taken -- had broken the hints'
	// chains through a large function's loops (Mandreel's sortMinDown, a
	// dozen moves a turn), while a value whose hint was an entry's edge
	// had taken an inner loop's group's register (array_for_of's iterator
	// again). left counts, by root, its members not yet given a location;
	// greg is, by root, 1 plus the register its first member was given;
	// gw is, by root, its heaviest member's weight. The unions done, these
	// take the tables only they used: gcap's, me's and mem's room, and mw,
	// which becomes gw in place.
	sc.wnext = mem[:nm]
	for i := range gm {
		r := sc.find(i)
		gm[r].weight = max(gm[r].weight, gm[i].weight)
		gm[i].room, gm[i].end = 0, 0
		if r == i {
			gm[i].room = gm[i].n
		}
	}
	clear(sc.wnext)
	// The intervals of each class, in order, for its pass -- the general
	// registers' from ord's start, the floating-point registers' from ints
	// on -- and, by place in ord, the root of each's group (rootIn).
	ord, rootIn := c.intervalRefs(n), c.ints(n)
	sc.words = c.intervalRefs(words)[:0]
	at := [2]int{0, n - floats}
	for _, it := range all {
		// all is in order of start.
		k := b2i(isFloat(it.v))
		ord[at[k]], rootIn[at[k]] = it, sc.root(it.v)
		at[k]++
		if it.v.Type == ssa.Tagged || it.v.Type == ssa.Ptr {
			sc.words = append(sc.words, it)
		}
	}
	c.lap(PhaseHints)
	sc.start = start
	sc.ord, sc.rootIn, sc.n, sc.floats, sc.nv, sc.iv, sc.run, sc.sclass = ord, rootIn, n, floats, nv, iv, run, sclass
	// What the calls cost an interval in a register (callSaves), kept
	// out of the scan's body: a body past the compiler's size for a large
	// function has no call of more than a few nodes inlined.
	sc.saves = c.callSavesOf(kv, pos, run)
	c.scan(sc)
	spills := c.assignSpillSlots(sc, all)
	c.phiBlocks = c.blockList(len(c.order))[:0]
	for _, b := range c.order {
		if len(b.Values) != 0 && b.Values[0].Op == ssa.OpPhi {
			c.phiBlocks = append(c.phiBlocks, b)
		}
	}
	c.coalesceRegs(sc, all, inOrder, most)
	if len(c.stackRuns) != 0 {
		sc.useCountRegister(pos)
	}
	spills = c.colorSpills(spills, sc.spilled, rec, xuses, live, start, end, count)
	c.coalesceLocalPhis(sc, live, end, xuses)
	// Raw 64-bit integers (Int64/Uint64) cannot sit raw in a single ValueStack
	// slot because arbitrary 64-bit bit patterns can decode as 0xFFF9 heap
	// Refs; remap each spilled Int64/Uint64 color to a dedicated pair of
	// consecutive zero-extended 32-bit half slots [slot, slot+1].
	var wideMap []int32
	for _, it := range sc.spilled[0] {
		if !isWideInt(it.v) {
			continue
		}
		l := &c.locs[it.v.ID]
		if l.spill < 0 {
			continue
		}
		if wideMap == nil {
			wideMap = c.int32s(spills)
		}
		mapped := wideMap[l.spill]
		if mapped == 0 {
			mapped = int32(spills) + 1
			wideMap[l.spill] = mapped
			spills += 2
		}
		l.spill = int(mapped) - 1
	}
	c.lap(PhaseScan)
	scanSpills := spills

	// What each native call saves: the values live across it in registers,
	// each in a slot of its own past the spill slots while it lives, which
	// a value saved later takes once it has ended, as the spill slots are
	// reused. The calls come in order, so the intervals begun before one
	// are kept as they are met, in their order, and dropped once they end.
	// home is, by value ID, 1 plus the slot a value saved across a call
	// is saved in, or 0.
	var home []int32
	var freeBuf [16]int
	free := freeBuf[:0]
	var freeWideBuf [4]int
	freeWide := freeWideBuf[:0]
	var openBuf [32]openSave
	open := openBuf[:0]
	nf := c.f.NumValues()
	next := 0
	{
		for _, v := range kv {
			gl := goesLive(v)
			if !savingCall(v) && !gl {
				// A call, native or Go's; or a Math function's call of
				// Go, which saves what lives across it too (mir's
				// mathCall); or a value whose operation calls Go out of
				// line (goesLive).
				continue
			}
			if v.Op == ssa.OpCall && iv[v.ID].v != nil && iv[v.ID].end == pos[v.ID] && (callCellLive == nil || !callCellLive[v.ID]) {
				// A native call's result nothing uses -- no value, state or
				// control, nor its keep cell's address (OpCallCell) -- is
				// stored nowhere (dropped).
				if c.dropped == nil {
					c.dropped = c.bools(nv)
				}
				c.dropped[v.ID] = true
			}
			if home == nil {
				home, c.saveAt = c.int32s(nv), c.ints(2*nv)
			}
			c.saveAt[2*v.ID] = len(c.saves)
			c.savers = c.appendValue(c.savers, v)
			p := pos[v.ID]
			// A value that goes live (goesLive) saves too what ends at it:
			// what its state reads, which its refusal's exit reads after Go
			// has had the registers (saved's cold).
			last := int32(p)
			if gl {
				last = int32(p - 1)
			}
			// Drop expired entries first so open never holds more than the
			// active registers live across this call.
			c.steps += len(open)
			kept := 0
			for i := range open {
				oi := open[i]
				if oi.end > last {
					if kept != i {
						open[kept] = oi
					}
					kept++
				} else if s := home[oi.id]; s != 0 {
					if oi.flags&4 != 0 {
						freeWide = append(freeWide, int(s)-1)
					} else {
						free = append(free, int(s)-1)
					}
					home[oi.id] = 0
				}
			}
			open = open[:kept]
			for ; next < len(all) && all[next].start < p; next++ {
				// Only what is live across this call and in a register is
				// saved; nor is a budget loop's, whose loop calls nothing,
				// nor a split value's, which no such call follows before
				// its last use but a frame state's (useRec's slotFar).
				it := all[next]
				if int32(it.end) <= last {
					continue
				}
				id := it.v.ID
				if id < nf {
					if l := c.locs[id]; l.reg >= 0 && l.spill < 0 {
						var fl uint16
						if isFloat(it.v) {
							fl |= 1
						}
						if it.v.Op == ssa.OpPhi {
							fl |= 2
						}
						if isWideInt(it.v) {
							fl |= 4
						}
						open = append(open, openSave{
							end:   int32(it.end),
							id:    int32(id),
							frame: c.frameResidentSlot(it.v),
							reg:   int16(l.reg),
							flags: fl,
						})
					}
				}
			}
			c.steps += len(open)
			sites := v.Calls()
			isGoCall := len(sites) != 0 && sites[0].Go != 0
			canFrameRes := frameSaves(v)
			vBlockID := int32(v.Block.ID) + 1
			for i := range open {
				oi := open[i]
				if sc.inHoleAt(int(oi.id), int(last)) {
					continue
				}
				wide := oi.flags&4 != 0
				s := int(home[oi.id]) - 1
				if s < 0 {
					if wide {
						if len(freeWide) != 0 {
							s, freeWide = freeWide[len(freeWide)-1], freeWide[:len(freeWide)-1]
						} else {
							s, spills = spills, spills+2
						}
					} else {
						if len(free) != 0 {
							s, free = free[len(free)-1], free[:len(free)-1]
						} else {
							s, spills = spills, spills+1
						}
					}
					home[oi.id] = int32(s) + 1
				}
				sv := saved{
					reg:    int(oi.reg),
					slot:   s,
					float:  oi.flags&1 != 0,
					wide:   wide,
					rawRef: isRawHeapRef(iv[oi.id].v),
					tagged: iv[oi.id].v != nil && iv[oi.id].v.Type == ssa.Tagged,
					id:     int(oi.id),
				}
				if canFrameRes && oi.frame >= 0 {
					o := int(oi.frame)
					if st := v.State; o < st.Len() {
						y := iv[oi.id].v
						if y.Op == ssa.OpUnboxF64 {
							y = y.Args[0]
						}
						if cur := st.Slot(o); cur == nil || cur == y {
							sv.frame = o + 1
						}
					}
				}
				if int(oi.end) <= p {
					// Read after it by its refusal's exit alone: its own
					// operands and state.
					sv.cold = true
				} else if isGoCall && oi.flags&2 == 0 {
					if r := &rec[oi.id]; r.def == vBlockID && int(oi.end) == p+1 && int(r.hot) <= p {
						// A call of Go's, defined in the call's block before
						// it and read after it only by its state, for its
						// refusal: restored there alone (saved's cold), the
						// code that goes on after the call not reading it
						// before the block's next pass makes it again.
						sv.cold = true
					}
				}
				c.saves = c.appendSaved(c.saves, sv)
			}
			c.saveAt[2*v.ID+1] = len(c.saves)
		}
	}
	c.spills = spills
	if c.opts.CheckAllocations {
		c.checkAllocation(iv, rec, scanSpills)
	}
	err := c.colorKeeps(iv, all, pos, kv)
	if err == nil {
		c.nativeCalls = c.makesNativeCalls(kv)
		// The native calls' records, past the keep cells and before the
		// header, which the frame's layout then places past them.
		c.lap(PhaseSaves)
		c.decideRecords()
		c.lap(PhaseRecords)
		c.layHeader()
		if len(spillHomes) != 0 {
			c.homeSpills(spillHomes, iv, pos)
		}
	}
	c.keepKeepList(kv)
	return err
}

// loopMasks are, by block ID, the loops each block is in, a bit for each
// of the function's first 64 loop headers: a loop's blocks those its
// header reaches that reach one of its back edges without passing it.
// Made once for a compile.
func (c *core) loopMasks() []uint64 {
	if c.masks != nil {
		return c.masks
	}
	f := c.f
	nb := numBlocks(f)
	masks := c.words(nb)
	in, fwd := c.bools(nb), c.bools(nb)
	var stackBuf [16]*ssa.Block
	stack := stackBuf[:0]
	k := 0
	for _, h := range f.Blocks {
		if !h.LoopHeader || k == 64 {
			continue
		}
		clear(in)
		clear(fwd)
		in[h.ID] = true
		stack = stack[:0]
		for i, p := range h.Preds {
			if h.Backedge[i] && !in[p.ID] {
				in[p.ID] = true
				stack = append(stack, p)
			}
		}
		for len(stack) > 0 {
			b := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, p := range b.Preds {
				if !in[p.ID] {
					in[p.ID] = true
					stack = append(stack, p)
				}
			}
		}
		fwd[h.ID] = true
		stack = append(stack[:0], h)
		for len(stack) > 0 {
			b := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, s := range b.Succs {
				if in[s.ID] && !fwd[s.ID] {
					fwd[s.ID] = true
					stack = append(stack, s)
				}
			}
		}
		for id, x := range fwd {
			if x {
				masks[id] |= 1 << k
			}
		}
		k++
	}
	c.masks = masks
	return masks
}

// keepHeld reports whether the object cell x is in may be held by a keep
// cell (ssa's Holder): its holder is in a keep cell -- a keep's, a call's
// result's, a BigInt's box's -- or in a cell of an object so held, or in a
// phi of such. A chain that ends in a frame's slot is
// not: the frame holds it, a native call's record lying past every slot
// of a value's (recordBase).
func keepHeld(x *ssa.Value) bool {
	h := x.Holder()
	if h == nil || h.Shadow == nil {
		return false
	}
	sh := h.Shadow
	switch sh.Op {
	case ssa.OpKeep, ssa.OpCallCell, ssa.OpBigCell:
		return true
	case ssa.OpPhi, ssa.OpElemCell, ssa.OpPropCell, ssa.OpCursorCell, ssa.OpUpvalueCell:
		budget := 32
		return keepSource(sh, &budget)
	}
	return false
}

// keepSource reports whether the value at shadow, a source, may be in a
// keep cell, or in an object one holds; past budget's sources looked
// at, through phis and cells, whether it may be at all.
func keepSource(shadow *ssa.Value, budget *int) bool {
	for shadow != nil {
		if *budget--; *budget < 0 {
			return true
		}
		switch shadow.Op {
		case ssa.OpKeep, ssa.OpCallCell, ssa.OpBigCell:
			return true
		case ssa.OpPhi:
			for _, a := range shadow.Args {
				if keepSource(a, budget) {
					return true
				}
			}
			return false
		}
		h := shadow.Holder()
		if h == nil {
			return false
		}
		shadow = h.Shadow
	}
	return false
}

// colorKeeps gives the keep cells the build numbered, one for each call's
// result and each kept value (ssa.Func.Keeps), cells of the frame by when
// each is live, as registers are given, as many as are live at once: a cell
// is written where its call or keep is, and read wherever a value whose
// source is there -- the cell's address (OpCallCell, OpKeep), a value it
// is the shadow of, a phi of such addresses, or a value whose shadow
// that phi is -- is live, in a register, a slot or a frame state an exit
// reads; to the join check past a call, for the values of the call's
// state (abi.ExitJoinLeft); and wherever a value read from a cell of the
// object it holds is (ssa's Holder), which the object's collection would
// free under it. A cell no value reads after its write, a call's result no
// one uses, is live at the write alone, and calls one after another share
// one. Cells whose intervals do not meet share a cell, the first free, in
// the order they begin.
//
// Where a cell is given and when it is read are not the same: the shadow of
// a phi, and the cell of an object a value was read from, live as long as the
// value does, which has its word itself. The maps name a cell only where its
// word is read (keepIvs), by a value whose shadow it is itself or through an
// address that an operation takes (sourceReads): named for the phi, it kept
// what a loop's variable was entered with for as long as the loop ran.
func (c *core) colorKeeps(iv []interval, all []*interval, pos []int, kv []*ssa.Value) error {
	f := c.f
	nk := f.Keeps
	c.keeps = 0
	if nk == 0 {
		return nil
	}
	lo, hi := c.int32s(nk), c.int32s(nk)
	for k := range lo {
		lo[k], hi[k] = -1, -1
	}
	extend := func(k int, a, b int32) {
		if lo[k] < 0 || a < lo[k] {
			lo[k] = a
		}
		if b > hi[k] {
			hi[k] = b
		}
	}
	// read is extend for a cell whose word is read from a to b.
	c.keepIvs = c.keepIvSlice(2 * nk)[:0]
	read := func(k int, a, b int32) {
		extend(k, a, b)
		c.keepIvs = c.appendKeepIv(c.keepIvs, keepIv{start: a, end: b, spill: int32(k)})
	}
	nf := f.NumValues()
	// cell is, by value ID, 1 plus the cell an address is of; for a cell
	// a keep cell may hold, or a phi of such, minus 1 minus its index in
	// sets, below.
	cell := c.int32s(nf)
	var phis []*ssa.Value
	var writers, joins []*ssa.Value
	hasBigBox := false
	for _, v := range kv {
		switch {
		case v.Op == ssa.OpBoxObject:
			if k, ok := keepCellIndex(v.Shadow); ok {
				it := &iv[v.Args[1].ID]
				read(k, int32(it.start), int32(it.end))
			}
		case v.WritesKeepCell():
			if v.Index < 0 || v.Index >= nk {
				return fmt.Errorf("%w: keep cell %d of %d", ErrUnsupported, v.Index, nk)
			}
			p := int32(pos[v.ID])
			extend(v.Index, p, p)
			writers = c.appendValue(writers, v)
			if v.Op == ssa.OpKeep {
				cell[v.ID] = int32(v.Index) + 1
			} else if v.Op == ssa.OpBigBox {
				hasBigBox = true
			}
		case v.Op == ssa.OpCallCell, v.Op == ssa.OpBigCell:
			if w := v.Args[0]; w.WritesKeepCell() {
				cell[v.ID] = int32(w.Index) + 1
			}
		case v.Op == ssa.OpJoinCheck:
			// The call's answer and the keeps it checks, which a check
			// reads from their cells (the backends' joinCheck).
			if w := v.Args[0]; w.WritesKeepCell() {
				read(w.Index, int32(pos[w.ID]), int32(pos[v.ID]))
			}
			for i := 1; i+1 < len(v.Args); i += 2 {
				if k := v.Args[i]; k.WritesKeepCell() {
					read(k.Index, int32(pos[k.ID]), int32(pos[v.ID]))
				}
			}
			joins = c.appendValue(joins, v)
		case v.Op == ssa.OpPhi && v.Type == ssa.Source:
			phis = c.appendValue(phis, v)
		}
	}
	// lastRead is sourceReads' answer for x, whose walk is made at the
	// first source asked for that may be of a keep cell.
	var reads []int32
	lastRead := func(x *ssa.Value) int32 {
		if reads == nil {
			reads = c.sourceReads(pos)
		}
		return reads[x.ID]
	}
	if nk <= 64 {
		var phiAt []int32
		var mergedBits valueSet
		if len(phis) != 0 {
			phiAt, mergedBits = c.int32s(nf), c.words(len(phis))
			for i, p := range phis {
				phiAt[p.ID] = int32(i) + 1
			}
			for grew := true; grew; {
				grew = false
				for i, p := range phis {
					m := mergedBits[i]
					for _, a := range p.Args {
						if k := cell[a.ID]; k > 0 {
							m |= uint64(1) << (k - 1)
						}
						if j := phiAt[a.ID]; j != 0 {
							m |= mergedBits[j-1]
						}
					}
					if m != mergedBits[i] {
						mergedBits[i] = m
						grew = true
					}
				}
			}
		}
		var setBits valueSet
		if len(c.heldCells) != 0 {
			n := 0
			for _, x := range c.heldCells {
				n++
				cell[x.ID] = int32(-n)
			}
			var held []*ssa.Value
			if len(phis) != 0 {
				held = phis[:0:0]
				for grew := true; grew; {
					grew = false
					for _, p := range phis {
						if cell[p.ID] < 0 {
							continue
						}
						for _, a := range p.Args {
							c.steps++
							if a.ID < nf && cell[a.ID] < 0 {
								n++
								cell[p.ID] = int32(-n)
								held = c.appendValue(held, p)
								grew = true
								break
							}
						}
					}
				}
			}
			setBits = c.words(n)
			for {
				grew, later := false, false
				for _, x := range c.heldCells {
					c.steps++
					sh := x.Holder().Shadow
					cur := int(-cell[x.ID] - 1)
					m := setBits[cur]
					if sh != nil && sh.ID < nf {
						if k := cell[sh.ID]; k > 0 {
							m |= uint64(1) << (k - 1)
						} else if k < 0 {
							m |= setBits[-k-1]
							later = later || int(-k-1) >= cur
						}
						if phiAt != nil {
							if j := phiAt[sh.ID]; j != 0 {
								m |= mergedBits[j-1]
							}
						}
					}
					if m != setBits[cur] {
						setBits[cur] = m
						grew = true
					}
				}
				for _, p := range held {
					i := int(-cell[p.ID] - 1)
					m := setBits[i]
					for _, a := range p.Args {
						if a.ID < nf && cell[a.ID] < 0 {
							c.steps++
							m |= setBits[-cell[a.ID]-1]
						}
					}
					if m != setBits[i] {
						setBits[i] = m
						grew = true
					}
				}
				// One pass is the fixpoint where no phi is held and no
				// cell's holder is a held cell the pass reached after it.
				if !grew || len(held) == 0 && !later {
					break
				}
			}
		}
		addMasked := func(v *ssa.Value, s, e int32) {
			var m uint64
			if k := cell[v.ID]; k > 0 {
				read(int(k)-1, s, e)
			} else if k < 0 {
				m |= setBits[-k-1]
			}
			if phiAt != nil {
				if j := phiAt[v.ID]; j != 0 {
					m |= mergedBits[j-1]
				}
			}
			if m != 0 {
				if to := lastRead(v); to >= s {
					for m := m; m != 0; m &= m - 1 {
						read(bits.TrailingZeros64(m), s, min(to, e))
					}
				}
			}
			if sh := v.Shadow; sh != nil && sh.ID < nf {
				if k := cell[sh.ID]; k > 0 {
					read(int(k)-1, s, e)
				} else if k < 0 {
					m |= setBits[-k-1]
				}
				if phiAt != nil {
					if j := phiAt[sh.ID]; j != 0 {
						m |= mergedBits[j-1]
					}
				}
			}
			for m != 0 {
				k := bits.TrailingZeros64(m)
				m &= m - 1
				extend(k, s, e)
			}
		}
		if phiAt == nil && len(c.heldCells) == 0 {
			for _, it := range all {
				if v := it.v; v.ID < nf {
					s, e := int32(it.start), int32(it.end)
					if k := cell[v.ID]; k > 0 {
						read(int(k)-1, s, e)
					}
					if sh := v.Shadow; sh != nil && sh.ID < nf {
						if k := cell[sh.ID]; k > 0 {
							read(int(k)-1, s, e)
						}
					}
				}
			}
		} else {
			for _, it := range all {
				if it.v.ID < nf {
					addMasked(it.v, int32(it.start), int32(it.end))
				}
			}
		}
		// A check that fails leaves at the call's state (abi.ExitJoinLeft),
		// which Go expands there: keep each state value's keep cell live
		// across the check.
		for _, j := range joins {
			w := j.Args[0]
			ds := w.State
			if lo := w.LeftOut(); lo != nil {
				ds = lo
			}
			if ds == nil {
				continue
			}
			s, e := int32(pos[w.ID]), int32(pos[j.ID])
			for _, x := range ds.All() {
				c.steps++
				if x != nil && x.ID < nf {
					addMasked(x, s, e)
				}
			}
		}
	} else {
		// The cells each phi of addresses may be the address of: its
		// arguments', through phis of phis, until none grows. phiAt is, by
		// value ID, 1 plus a phi's index in phis, or 0; merged, by that index,
		// its cells.
		var phiAt []int32
		var merged [][]int
		if len(phis) != 0 {
			phiAt, merged = c.int32s(nf), c.intSlices(len(phis))
			for i, p := range phis {
				phiAt[p.ID] = int32(i) + 1
			}
			for grew := true; grew; {
				grew = false
				for i, p := range phis {
					for _, a := range p.Args {
						if k := int(cell[a.ID]); k > 0 {
							if !slices.Contains(merged[i], k-1) {
								merged[i] = c.appendInt(merged[i], k-1)
								grew = true
							}
						}
						if j := phiAt[a.ID]; j != 0 {
							for _, k := range merged[j-1] {
								if !slices.Contains(merged[i], k) {
									merged[i] = c.appendInt(merged[i], k)
									grew = true
								}
							}
						}
					}
				}
			}
		}
		// sets are the keep cells that hold a held cell's object, or a phi of
		// such cells' (cell's negative entries).
		var sets [][]int
		of := func(x *ssa.Value) []int {
			if x == nil || x.ID >= nf || cell[x.ID] >= 0 {
				return nil
			}
			return sets[-cell[x.ID]-1]
		}
		if len(c.heldCells) != 0 {
			n := 0
			for _, x := range c.heldCells {
				n++
				cell[x.ID] = int32(-n)
			}
			var held []*ssa.Value
			if len(phis) != 0 {
				held = phis[:0:0]
				for grew := true; grew; {
					grew = false
					for _, p := range phis {
						if cell[p.ID] < 0 {
							continue
						}
						for _, a := range p.Args {
							c.steps++
							if a.ID < nf && cell[a.ID] < 0 {
								n++
								cell[p.ID] = int32(-n)
								held = c.appendValue(held, p)
								grew = true
								break
							}
						}
					}
				}
			}
			sets = c.intSlices(n)
			for {
				grew, later := false, false
				for _, x := range c.heldCells {
					c.steps++
					sh := x.Holder().Shadow
					cur := int(-cell[x.ID] - 1)
					if sh != nil && sh.ID < nf {
						if k := int(cell[sh.ID]); k < 0 {
							later = later || int(-k-1) >= cur
						} else if k > 0 {
							if !slices.Contains(sets[cur], k-1) {
								sets[cur] = c.appendInt(sets[cur], k-1)
								grew = true
							}
						}
						if phiAt != nil {
							if j := phiAt[sh.ID]; j != 0 {
								for _, k := range merged[j-1] {
									if !slices.Contains(sets[cur], k) {
										sets[cur] = c.appendInt(sets[cur], k)
										grew = true
									}
								}
							}
						}
					}
					for _, k := range of(sh) {
						c.steps++
						if !slices.Contains(sets[cur], k) {
							sets[cur] = c.appendInt(sets[cur], k)
							grew = true
						}
					}
				}
				for _, p := range held {
					i := int(-cell[p.ID] - 1)
					for _, a := range p.Args {
						for _, k := range of(a) {
							c.steps++
							if !slices.Contains(sets[i], k) {
								sets[i] = c.appendInt(sets[i], k)
								grew = true
							}
						}
					}
				}
				// One pass is the fixpoint where no phi is held and no
				// cell's holder is a held cell the pass reached after it.
				if !grew || len(held) == 0 && !later {
					break
				}
			}
		}
		addLarge := func(v *ssa.Value, s, e int32) {
			for i, x := range [2]*ssa.Value{v, v.Shadow} {
				if x == nil || x.ID >= nf {
					continue
				}
				if k := int(cell[x.ID]); k > 0 {
					read(k-1, s, e)
				} else if k < 0 {
					for _, kk := range sets[-k-1] {
						c.steps++
						extend(kk, s, e)
						if i == 0 && lastRead(x) >= s {
							read(kk, s, min(lastRead(x), e))
						}
					}
				}
				if phiAt != nil {
					if j := phiAt[x.ID]; j != 0 {
						for _, kk := range merged[j-1] {
							extend(kk, s, e)
							if i == 0 && lastRead(x) >= s {
								read(kk, s, min(lastRead(x), e))
							}
						}
					}
				}
			}
		}
		for _, it := range all {
			if it.v.ID < nf {
				addLarge(it.v, int32(it.start), int32(it.end))
			}
		}
		for _, j := range joins {
			w := j.Args[0]
			ds := w.State
			if lo := w.LeftOut(); lo != nil {
				ds = lo
			}
			if ds == nil {
				continue
			}
			s, e := int32(pos[w.ID]), int32(pos[j.ID])
			for _, x := range ds.All() {
				c.steps++
				if x != nil && x.ID < nf {
					addLarge(x, s, e)
				}
			}
		}
	}
	// An exit's code writes a BigInt's box to its cell (bigRebox) wherever a
	// state names its value, whether the code has made one before or not:
	// where the BigInt it boxes is live. No other keep may have the cell
	// there: that of the call whose throw a handler catches is read past the
	// exit's records (catchTo). The word of a box the code makes is read as
	// its value is, above; one made only at exits (findLazy) has no others.
	if hasBigBox {
		for _, v := range writers {
			if v.Op != ssa.OpBigBox {
				continue
			}
			// The intervals are by value ID.
			if it := &iv[v.Args[0].ID]; it.v == nil {
				continue
			} else if c.isLazy(v) {
				read(v.Index, int32(it.start), int32(it.end))
			} else {
				extend(v.Index, int32(it.start), int32(it.end))
			}
		}
	}
	// In the order they begin, then by number: pack (lo[k], k) into uint64 so
	// we can detect already-sorted lists and sort without a closure or indirect
	// lo[a] lookups.
	order := c.words(nk)[:0]
	sorted := true
	var prev uint64
	for k := range nk {
		if lo[k] >= 0 {
			w := uint64(uint32(lo[k]))<<32 | uint64(uint32(k))
			if len(order) != 0 && w < prev {
				sorted = false
			}
			prev = w
			order = append(order, w)
		}
	}
	if !sorted {
		if len(order) <= 24 {
			for i := 1; i < len(order); i++ {
				x := order[i]
				j := i - 1
				for j >= 0 && order[j] > x {
					order[j+1] = order[j]
					j--
				}
				order[j+1] = x
			}
		} else {
			slices.Sort(order)
		}
	}
	// Each cell taken is the first free: the cells live are a heap of
	// their ends, shifted 32 bits, and numbers, those that end before a
	// keep begins given to free, a heap of numbers, as it is met.
	// A keep no value writes or reads -- its call built, then dropped as
	// the passes found its block unreachable -- is given no cell
	// (-1): it is not cell 0, which is another's, or, with no cell given at
	// all, the slot past the spill slots, the level's header's first word
	// (layHeader).
	phys := c.int32s(nk)
	for k := range phys {
		phys[k] = -1
	}
	live, free := c.words(nk)[:0], c.words(nk)[:0]
	n := 0
	for _, w := range order {
		k := int(uint32(w))
		lk := int32(w >> 32)
		for len(live) > 0 && int32(live[0]>>32) < lk {
			var top uint64
			top, live = popLeast(live)
			free = pushLeast(free, uint64(uint32(top)))
		}
		var at uint64
		if len(free) > 0 {
			at, free = popLeast(free)
		} else {
			at = uint64(n)
			n++
		}
		phys[k] = int32(at)
		live = pushLeast(live, uint64(uint32(hi[k]))<<32|at)
	}
	// When each cell holds a word that is read, for the maps of the calls
	// (keepChanges).
	for i := range c.keepIvs {
		c.keepIvs[i].spill = phys[c.keepIvs[i].spill]
	}
	keepSorted := true
	for i := 1; i < len(c.keepIvs); i++ {
		if c.keepIvs[i].start < c.keepIvs[i-1].start {
			keepSorted = false
			break
		}
	}
	if !keepSorted {
		slices.SortFunc(c.keepIvs, func(a, b keepIv) int { return cmp.Compare(a.start, b.start) })
	}
	for _, v := range writers {
		v.Index = int(phys[v.Index])
	}
	f.Keeps, c.keeps = n, n
	return nil
}

// trackedSource reports whether a is an ssa.Source value that colorKeeps may
// ask sourceReads about: a source phi, or a held cell whose holder may come
// from a keep cell.
func trackedSource(a *ssa.Value) bool {
	if a.Type != ssa.Source {
		return false
	}
	switch a.Op {
	case ssa.OpPhi:
		return true
	case ssa.OpElemCell, ssa.OpPropCell, ssa.OpCursorCell, ssa.OpUpvalueCell:
		return keepHeld(a)
	}
	return false
}

// sourceReads is, by value ID, the last place an operation reads what a
// source -- a cell's address -- is the address of, or math.MaxInt32 where one
// does in another block than the source's, at a block's end or through a phi;
// -1 where none does, the source being the shadow of values alone. Of the
// shadows only a join's check reads any (joinCheck).
func (c *core) sourceReads(pos []int) []int32 {
	reads := c.int32s(c.f.NumValues())
	for i := range reads {
		reads[i] = -1
	}
	var todo []*ssa.Value // the phis read, whose arguments are then
	use := func(x *ssa.Value, b *ssa.Block, p int) {
		if x == nil || x.Type != ssa.Source || reads[x.ID] == math.MaxInt32 {
			return
		}
		to := int32(math.MaxInt32)
		if x.Block == b && x.Op != ssa.OpPhi {
			to = int32(p)
		} else if x.Op == ssa.OpPhi {
			todo = c.appendValue(todo, x)
		}
		reads[x.ID] = max(reads[x.ID], to)
	}
	for i := 0; i < len(c.srcUses); i += 2 {
		c.steps++
		v, a := c.srcUses[i], c.srcUses[i+1]
		in := v.Block
		if c.isFused(v) || c.isLazy(v) {
			in = nil // read where v is made
		}
		use(a, in, pos[v.ID]+1) // what a routine reads after script too
	}
	for _, b := range c.order {
		if b.Control != nil {
			use(b.Control, nil, 0)
		}
	}
	for len(todo) > 0 {
		x := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		for _, a := range x.Args {
			c.steps++
			use(a, nil, 0)
		}
	}
	return reads
}

// pushLeast adds x to h, a heap of its least word first, whose array has
// the room.
func pushLeast(h []uint64, x uint64) []uint64 {
	h = append(h, x)
	for i := len(h) - 1; i > 0; {
		up := (i - 1) / 2
		if h[i] >= h[up] {
			break
		}
		h[i], h[up] = h[up], h[i]
		i = up
	}
	return h
}

// popLeast takes the least word from h, pushLeast's.
func popLeast(h []uint64) (uint64, []uint64) {
	top, last := h[0], len(h)-1
	h[0], h = h[last], h[:last]
	for i := 0; ; {
		m, l, r := i, 2*i+1, 2*i+2
		if l < len(h) && h[l] < h[m] {
			m = l
		}
		if r < len(h) && h[r] < h[m] {
			m = r
		}
		if m == i {
			return top, h
		}
		h[i], h[m] = h[m], h[i]
		i = m
	}
}

// savesOf is what native call v saves (saves).
func (c *core) savesOf(v *ssa.Value) []saved {
	if c.saveAt == nil || 2*v.ID+1 >= len(c.saveAt) {
		return nil
	}
	return c.saves[c.saveAt[2*v.ID]:c.saveAt[2*v.ID+1]]
}

// operandsLive reports whether a call's operands, a state's slots from ops
// on, all have a location or can be made: none is a load left lazy, which
// only its own slot holds, and the call writes them where its callee has
// them (directOperand). A call is never in an entry block, so none is.
func (c *core) operandsLive(s *ssa.FrameState, ops int) bool {
	for i := ops; i < s.Own()-s.Args; i++ {
		if x := s.Slot(i); x == nil || x.Op == ssa.OpLoadSlot && c.isLazy(x) {
			return false
		}
	}
	return true
}

// inlineLevels are the inlined frames an exit in state s makes, the
// outermost first (ssa.InlineState).
func inlineLevels(s *ssa.FrameState) []*ssa.InlineState {
	var levels []*ssa.InlineState
	for in := s.Inline; in != nil; in = in.Parent {
		levels = append(levels, in)
	}
	slices.Reverse(levels)
	return levels
}

// b2u is 1 for true, 0 for false.
func b2u(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// entryAt is the entry block for pc, or nil if the code has none there.
func (c *core) entryAt(pc int) *ssa.Block {
	for _, e := range c.f.Entries {
		if e.PC == pc {
			return e.Block
		}
	}
	return nil
}

// cellSource reports whether a shadow is a cell's address whatever happens
// at run time -- a property's, an element's, a global binding's, the
// context's: a call's result's or a kept value's keep cell -- and never a
// slot or -1, so that the value is read there with no decoding
// (sourceAddr) and no test.
func cellSource(s *ssa.Value) bool {
	switch s.Op {
	case ssa.OpPropCell, ssa.OpHolderCell, ssa.OpElemCell, ssa.OpGlobalCell, ssa.OpLexCell, ssa.OpBindingCell, ssa.OpStringMethod, ssa.OpStringChar, ssa.OpCodeChar, ssa.OpCodeCharOr, ssa.OpTypeofCell, ssa.OpSubstringChar, ssa.OpStringAtOr, ssa.OpStringProp, ssa.OpCallCell, ssa.OpBigCell, ssa.OpConstCell, ssa.OpUpvalueCell, ssa.OpLocalCell, ssa.OpKeep,
		ssa.OpCursorCell:
		return true
	}
	return false
}

// numberWord is a number's bits as a word: NaN canonical.
func (c *core) numberWord(bits uint64) uint64 {
	if math.IsNaN(math.Float64frombits(bits)) {
		return c.enc.CanonicalNaN
	}
	return bits
}

// holeConst reports whether x is an array literal's hole: the uninitialized
// constant in SSA, as in the register code's registers, but holeWord in an
// array's elements. What stores a literal's element writes holeWord for it.
func holeConst(x *ssa.Value) bool {
	return x.Op == ssa.OpConst && x.Const.Kind == ir.Uninitialized
}

// constWord is a tagged constant's word.
func (c *core) constWord(k ir.Value) uint64 {
	switch k.Kind {
	case ir.Number:
		return numberConst(c.numberWord(k.Bits))
	case ir.Undefined:
		return c.enc.Undefined
	case ir.Null:
		return c.enc.Null
	case ir.Boolean:
		if k.Bits != 0 {
			return c.enc.True
		}
		return c.enc.False
	case ir.Uninitialized:
		return c.enc.Uninitialized
	case ir.Word:
		// A word written as it is: an object the code does not make, its
		// shape, its prototype (abi.VirtualBase).
		return k.Bits
	}
	panic(fmt.Sprintf("tagged constant of kind %d", k.Kind))
}

// maxConstString is the longest string constant, in bytes, a strict
// equality compares a string with as immediates (strConstOf).
const maxConstString = 64

// strConstOf is v's operands, an OpEqTagged's, where one is a string
// constant that is known (constString), ASCII and of no more than
// maxConstString bytes: the other and the string; false for any other.
func strConstOf(v *ssa.Value) (*ssa.Value, string, bool) {
	for i, y := range v.Args[:2] {
		k, ok := constString(y)
		if !ok || len(k) > maxConstString {
			continue
		}
		ascii := true
		for j := 0; j < len(k); j++ {
			ascii = ascii && k[j] < 0x80
		}
		if ascii {
			return v.Args[1-i], k, true
		}
	}
	return nil, "", false
}

// strictWith reports whether v is a strict equality with the string constant k
// that strictConst compares with as immediates.
func strictWith(v, k *ssa.Value) bool {
	if v.Op != ssa.OpEqTagged || v.Index != 1 {
		return false
	}
	x, _, ok := strConstOf(v)
	return ok && x != k
}

// strBytes compares n bytes as chunk compares a chunk of size bytes at at
// -- 8, 4, 2 or 1 -- in as few as cover them: words, the last overlapping
// the one before where n is not a multiple of 8; below a word, two halves
// that may overlap.
func strBytes(n int, chunk func(at, size int)) {
	switch {
	case n >= 8:
		for at := 0; at+8 <= n; at += 8 {
			chunk(at, 8)
		}
		if n%8 != 0 {
			chunk(n-8, 8)
		}
	case n >= 4:
		chunk(0, 4)
		if n > 4 {
			chunk(n-4, 4)
		}
	case n >= 2:
		chunk(0, 2)
		if n > 2 {
			chunk(n-1, 1)
		}
	case n == 1:
		chunk(0, 1)
	}
}

func exitKind(aux int) uint64 {
	switch ir.ExitKind(aux) {
	case ir.HostExit:
		return abi.ExitHost
	case ir.BudgetExit:
		// A leave at a loop's header (ssa's BlockExit of a loop around
		// on-stack replacement's), where the frame goes on as after a
		// poll.
		return abi.ExitPoll
	}
	return abi.ExitDeopt
}

// The frame. Its window's registers, from the window register: all of
// them in a frame Go entered (a host's call, on-stack replacement, a
// resumption), which the code reads in place; the parameters alone
// (ssa.Func's Params: the function, the receiver and the arguments) in a
// frame a native call entered (callEntry, tailEntry), whose registers past
// them are undefined at its start -- constants, not loads (ssa's
// entryLoad) -- and have no slot. Past those, from the operands' register:
// a register program's scratch slots (ssa.Func's Scratch) below it, then
// the operands, the loops' slots, the homes and the inlined frames native
// calls are made from (pastStack), whose last two slots a native call's
// frame record lies in. The same code runs on either: what it reads in
// memory is a parameter, through the window register, or a slot past the
// registers, through the operands' register (slotAddr), and a register past
// the parameters only where a frame Go entered is, at an entry of its other
// than the start's.

// pastStack is how many slots the frame takes from its operands' first --
// the operands' register, regStack -- on: its operands, or more, to the
// end of its loops' slots (ssa.Func's LoopsEnd), its homes and its inlined
// frames native calls are made from, its header, and the four of its native
// calls' frame records (recordBase). The frames of its native callees
// start there.
func (c *core) pastStack() int { return c.recordBase() + abi.RecordRoom }

// recordBase is where a native call's frame record lies, in slots past the
// frame's operands' first: the frame's last four, past the header, whose
// core is the two slots below them, six slots below the frame's end in
// every code (abi.CoreDisp) -- the stack's top while the level runs on
// top, its native callee's window while one runs -- where the handlers and
// Go find it without the level's code. Every code keeps the four, a native call's
// record where it makes one, and where a frame a native call entered with
// its parameters alone (ssa.Func's ParamsOnly) has a call Go makes from it
// write its callee's record, at the stack's top (the VM's
// jitRegGoCallMade).
func (c *core) recordBase() int { return c.pastValues() }

// pastValues is pastStack's slots for the code's values alone: its
// operands, loops' slots, homes and inlined frames (valuesEnd), its
// registers' homes past them (layRegHomes), its spill slots past those
// (spillDisp), its keep cells past them (keepDisp), its native calls'
// records past those (decideRecords) and its header past them
// (layHeader).
func (c *core) pastValues() int { return c.headerBase() + c.headerSlots }

// recordsBase is where the native calls' records begin (decideRecords),
// in slots past the frame's operands' first: past the keep cells.
func (c *core) recordsBase() int { return c.keepBase() + c.keeps }

// headerBase is where the level's header begins (layHeader), in slots
// past the frame's operands' first: past the native calls' records.
func (c *core) headerBase() int { return c.recordsBase() + c.recRefs + c.recNums }

// layHeader lays the level's header past the native calls' records
// (decideRecords), which lie past the keep cells, one 8-byte slot per word,
// only those the code uses: Open and Upvalues; CellsKept and Cells, for code
// whose captured locals are in cells; CallTarget and CallCallee, each a slot,
// for code that calls a function of script (noteHeaderOp); AwaitJob, for an
// async function's code; and last, its core, Depth and Closure, the two
// 8-byte slots every window above the level finds at the same place below it
// (abi.CoreDisp = -48).
func (c *core) layHeader() {
	for i := range c.header {
		c.header[i] = -1
	}
	base := c.headerBase()
	slot := base
	lay := func(ws ...abi.LevelWord) {
		for _, w := range ws {
			c.header[w] = int32(slot)
			slot++
		}
	}
	lay(abi.LevelOpen, abi.LevelUpvalues)
	if c.f.Cells {
		lay(abi.LevelCellsKept, abi.LevelCells)
	}
	if c.hdrCallTarget {
		lay(abi.LevelCallTarget)
	}
	if c.hdrCallCallee {
		lay(abi.LevelCallCallee)
	}
	if c.hdrAwaits {
		lay(abi.LevelAwaitJob)
	}
	if c.f.This {
		lay(abi.LevelThisNum)
		lay(abi.LevelInstanceNum)
		lay(abi.LevelNewTarget, abi.LevelFunction)
	} else if c.f.NewTarget {
		// The new.target its construction gave it, which Go reads for
		// the frames it makes of the level (the VM's jitRegPushLevel,
		// jitRegFrameRun): the run's context, every level's, holds the
		// last construction's, a nested one's.
		lay(abi.LevelNewTarget)
	}
	if c.hdrTailsSelf {
		lay(abi.LevelTailFrame, abi.LevelFrameThis)
	}
	if c.f.FrameArgs {
		lay(abi.LevelArgc, abi.LevelArgcRef)
	}
	if c.f.Loops {
		lay(abi.LevelLoop)
	}
	if c.f.GenEntry {
		lay(abi.LevelGenObject)
		lay(abi.LevelGenCursor)
	}
	lay(abi.LevelDepth, abi.LevelClosure)
	c.headerSlots = slot - base
}

// derivedWord is a word of a derived constructor's header (ssa.Func's
// This) and the context's word its entry takes it from.
type derivedWord struct {
	from int32
	w    abi.LevelWord
}

// derivedWords are the header words an entry takes from the context,
// where its native caller, or the call in tail position that gave it the
// frame, wrote them for it (each backend's derivedEntry): a derived
// constructor's, and those of code with calls of itself in tail position.
// The code takes those its header lays.
func (c *core) derivedWords() [6]derivedWord {
	return [6]derivedWord{
		{abi.OffThis + c.enc.NumOffset, abi.LevelThisNum},
		{abi.OffInstance + c.enc.NumOffset, abi.LevelInstanceNum},
		{abi.OffNewTarget, abi.LevelNewTarget}, {abi.OffFunction, abi.LevelFunction},
		{abi.OffTailFrame, abi.LevelTailFrame}, {abi.OffFrameThis, abi.LevelFrameThis},
	}
}

// noteHeaderOp notes, of value v, what the level's header lays a word for
// (layHeader): a call of a function of script, not Go, natively or in
// tail position (ssa.OpTailSelf), whose checks keep what they found in the
// level's CallTarget and CallCallee; a call of itself in tail position,
// which gives its frame up (TailFrame, FrameThis); an await (AwaitJob).
// Noted in findLazy's walk of every value, where three walks of their own
// had been a sixth of the saves' phase: by its switch on the operation,
// for these operations alone: a call for every value had been 4% of the
// preparation's time in Octane's Typescript.
func (c *core) noteHeaderOp(v *ssa.Value) {
	switch v.Op {
	case ssa.OpTailSelf:
		c.hdrCallCallee, c.hdrTailsSelf = true, true
	case ssa.OpCall:
		if sites := v.Calls(); len(sites) != 0 {
			s0 := sites[0]
			if s0.Go == 0 {
				if len(sites) > 1 || s0.Generic || s0.Table != 0 {
					c.hdrCallTarget, c.hdrCallCallee = true, true
				} else if s0.ByCode != 0 || s0.ArrowThis || s0.Forward || s0.Via != 0 || s0.FromPair {
					c.hdrCallCallee = true
				}
			} else if _, replace, ok := numberParts(s0, len(v.Args), c.enc); ok && !replace {
				c.hdrNumberOutCtx = true
			}
		}
	case ssa.OpAwaitReady:
		c.hdrAwaits = true
	}
}

// ErrLayout is a compile's refusal for a word of the frame its emitter
// reads or writes and its layout did not lay (hvo), or for a call with no
// map of what is live in the frame there (finishCalls): a bug of the
// emitter's, not of the function's, which the VM's tests fail on.
var ErrLayout = errors.New("mir: a word the frame's layout did not lay")

// hvo is the displacement of the level's header word w from the
// operands' register (each backend's kvr). A word the code keeps none of
// (layHeader) is a bug of its emitter.
func (c *core) hvo(w abi.LevelWord) int32 {
	slot := c.header[w]
	if slot < 0 {
		panic(fmt.Errorf("%w: the level's header word %d", ErrLayout, w))
	}
	return slot * c.enc.ValueSize
}

// snapshotDisp is the displacement, from the operands' register (kvr), of
// the register snapshot the code's calls of Go push past the frame's end
// (the backends' savingCall): where a native callee's window would start.
func (c *core) snapshotDisp() int32 { return int32(c.pastStack()) * c.enc.ValueSize }

// snapshotRegs is the registers the snapshot holds in order (abi.ExitFrame's
// Snapshot): the code's allocatable general registers, then its float ones.
// The returned slice may be backed by core and must not be mutated or retained
// past the compile without copying.
func (c *core) snapshotRegs() []uint8 {
	if c.snapRegsSet {
		return c.snapRegs
	}
	c.snapRegsSet = true
	g, f := c.usedRegs(c.gprs, false), c.usedRegs(c.fprs, true)
	n := len(g) + len(f)
	if n == 0 {
		return nil
	}
	var out []uint8
	if n <= len(c.snapRegsBuf) {
		out = c.snapRegsBuf[:0]
	} else {
		out = make([]uint8, 0, n)
	}
	for _, r := range g {
		out = append(out, uint8(r))
	}
	for _, r := range f {
		out = append(out, uint8(r)|abi.SnapFloat)
	}
	c.snapRegs = out
	return out
}

// valueShift is log2(ValueSize): 3 for 8-byte engine-heap Values.
func (c *core) valueShift() uint8 { return 3 }

// snapshotWordDisp is the displacement, from the operands' register, of
// register r's word in the snapshot (abi.SnapshotWord).
func (c *core) snapshotWordDisp(r int, float bool) int32 {
	want := uint8(r)
	if float {
		want |= abi.SnapFloat
	}
	for i, x := range c.snapshotRegs() {
		if x == want {
			return c.snapshotDisp() + int32(i)*c.enc.ValueSize + c.enc.NumOffset
		}
	}
	panic(fmt.Errorf("%w: a register the snapshot does not hold", ErrLayout))
}

// snapshotSlots is how many slots past the frame's end the code's calls of
// Go that save every register take while Go runs (savingCall): one slot per
// allocatable register the code uses and the link word; 0 for code that
// makes no such call.
func (c *core) snapshotSlots(used bool) int {
	if !used {
		return 0
	}
	n := len(c.usedRegs(c.gprs, false)) + len(c.usedRegs(c.fprs, true))
	return n + 1
}

// keepBase is where the frame's keep cells begin, in slots past its
// operands' first: past its spill slots.
func (c *core) keepBase() int { return c.spillBase() + c.spills }

// keepDisp is the displacement of keep cell k, from the operands'
// register (each backend's kvr): a slot of the frame, a value whose words
// the collector and Go read where the code keeps them, as V8's frame keeps
// its tagged slots.
func (c *core) keepDisp(k int) int32 { return int32(c.keepBase()+k) * c.enc.ValueSize }

// keepSlot is the slot of keep cell k past the frame's operands' first, as
// a call of Go names it (abi.GoCallState's Keep, abi.Context's GoKeep,
// abi.Context.KeepAt), or abi.NoKeep for k below 0, none.
func (c *core) keepSlot(k int) uint64 {
	if k < 0 {
		return abi.NoKeep
	}
	return uint64(c.keepBase() + k)
}

// layRegHomes gives a home past the frame's values (valuesEnd) to each
// register past the parameters that the code reads or writes in memory, for
// code whose frame a native call enters with its parameters alone
// (ssa.Func's ParamsOnly), which has no slot for one: a register an entry
// other than the start loads (OpLoadSlot) -- a loop's header Go enters, a
// handler's entry a call of Go's throw goes on at natively (catchStub) --
// and its slot's address as a value's source (OpConstSource). A register
// none of those reads has no slot in such a frame: a continuation that
// goes on natively writes it nowhere (noSlot), the code reading it from
// memory nowhere after. Every access of the register's slot is its home's
// (slotAddr): an entry Go makes, whose frame has the register, copies it
// there first (block), and an exit reads it there and writes it to the
// register (abi.ExitFrame's RegHomes). V8-like: V8's optimized frame keeps what its
// code reads of a value in a spill slot of its own, not in the interpreter's
// register; ours keeps it at the slot's place in the frame state, so that a
// frame Go entered and one a call entered share the code. A generator's code,
// whose frame is its values, whole, has none.
func (c *core) layRegHomes(h regHomesFound) {
	f := c.f
	c.regHomes, c.nRegHomes, c.homeEvery, c.homeMark = nil, 0, nil, nil
	c.homesKept, c.entryHomesKept = nil, nil
	end := c.valuesEnd()
	c.spillAt = end + 1
	homes := h.homes
	if homes == nil {
		return
	}
	for i := f.Params; i < f.FrameLocals; i++ {
		if homes[i] == 0 {
			homes[i] = int32(end + c.nRegHomes)
			c.nRegHomes++
		} else {
			homes[i] = -1
		}
	}
	c.spillAt = end + c.nRegHomes + 1
	if c.nRegHomes != 0 {
		c.regHomes = homes
		c.homeEvery, c.homeMark = h.every, c.bools(f.FrameLocals)
	}
}

// regHomesFound is what findLazy's walk over the values finds for
// layRegHomes: by register, 0 for one that needs a home, -1 for one that
// does not (homes); and those every entry Go makes copies (every).
type regHomesFound struct {
	homes []int32
	every []bool
}

// homesBegin is the start of findLazy's search for the registers that
// need homes (layRegHomes): none where the code has none to give.
func (c *core) homesBegin() regHomesFound {
	f := c.f
	if !f.ParamsOnly || f.GenEntry || f.Params >= f.FrameLocals {
		return regHomesFound{}
	}
	homes := c.int32s(f.FrameLocals)
	for i := range homes {
		homes[i] = -1
	}
	return regHomesFound{homes: homes}
}

// mark notes v, a load or a slot's address of block b, for layRegHomes.
func (h *regHomesFound) mark(c *core, b *ssa.Block, v *ssa.Value) {
	f := c.f
	if h.homes == nil || v.Aux < f.Params || v.Aux >= f.FrameLocals {
		return
	}
	h.homes[v.Aux] = 0
	if v.Op == ssa.OpConstSource || b.PC >= 0 {
		if h.every == nil {
			h.every = c.bools(f.FrameLocals)
		}
		h.every[v.Aux] = true
	}
}

// entryHomes is the code's Code.EntryHomes: for each entry Go makes but
// the start, the homes it reads (homesIn).
func (c *core) entryHomes() []abi.EntryHome {
	_, entries := c.keptHomes()
	return entries
}

// keptHomes is the code's own copy of its homes (regHomes, abi.ExitFrame's
// RegHomes) and its entries' (entryHomes), in one array made once: the
// entries' records are three int32s each, past the homes.
func (c *core) keptHomes() ([]int32, []abi.EntryHome) {
	if c.nRegHomes == 0 {
		return nil, nil
	}
	if c.homesKept != nil {
		return c.homesKept, c.entryHomesKept
	}
	k := 0
	for _, e := range c.f.Entries {
		if e.PC == 0 {
			continue
		}
		need := c.homesIn(e.Block)
		for i, h := range c.regHomes {
			if h >= 0 && need != nil && need[i] {
				k++
			}
		}
	}
	n := len(c.regHomes)
	const words = int(unsafe.Sizeof(abi.EntryHome{}) / 4)
	buf := make([]int32, n+words*k)
	copy(buf, c.regHomes)
	var entries []abi.EntryHome
	if k != 0 {
		entries = unsafe.Slice((*abi.EntryHome)(unsafe.Pointer(&buf[n])), k)[:0]
		for _, e := range c.f.Entries {
			if e.PC == 0 {
				continue
			}
			need := c.homesIn(e.Block)
			for i, h := range c.regHomes {
				if h >= 0 && need != nil && need[i] {
					entries = append(entries, abi.EntryHome{PC: int32(e.PC), Reg: int32(i), Home: h})
				}
			}
		}
		slices.SortFunc(entries, func(a, b abi.EntryHome) int { return int(a.PC) - int(b.PC) })
	}
	c.homesKept, c.entryHomesKept = buf[:n:n], entries
	return c.homesKept, c.entryHomesKept
}

// homesIn is, by register, the homes an entry Go makes at entry block b
// copies from the window (entryHomes): those of the registers b loads, and
// those any place may read (homeEvery) -- a slot's address taken as a
// source, a load past the entries. A home only another entry's loads read
// is that entry's to fill, and a native catch's continuation writes those
// its handler's entry reads. nil for none.
func (c *core) homesIn(b *ssa.Block) []bool {
	if c.nRegHomes == 0 {
		return nil
	}
	m, some := c.homeMark, false
	if c.homeEvery != nil {
		copy(m, c.homeEvery)
		some = slices.Contains(m, true)
	} else {
		clear(m)
	}
	for _, v := range b.Values {
		if v.Op == ssa.OpLoadSlot {
			if _, ok := c.regHome(v.Aux); ok {
				m[v.Aux], some = true, true
			}
		}
	}
	if !some {
		return nil
	}
	return m
}

// noSlot reports whether register i has no slot where the code keeps it,
// in a frame a native call enters with its parameters alone: past them,
// with no home (layRegHomes), as no code past an entry reads it from
// memory. An exit that goes on natively (exitThen's then) writes it
// nowhere; one to Go writes the interpreter's frame, which has it.
func (c *core) noSlot(i int) bool {
	if !c.f.ParamsOnly || c.f.GenEntry || i < c.f.Params || i >= c.f.FrameLocals {
		return false
	}
	_, homed := c.regHome(i)
	return !homed
}

// recSlot is the slot an exit's record writes for slot i: where the code
// keeps it (liveSlot) for an exit that goes on natively (live), which reads
// it there again; i's place (ssa.Func's SlotAt), where the interpreter's
// frame has it, for one to Go.
func (c *core) recSlot(i int, live bool) uint64 {
	if live {
		return uint64(c.liveSlot(i))
	}
	return uint64(c.f.SlotAt(i))
}

// liveSlot is the slot number the code keeps slot i at: a register's home
// past the frame's values (layRegHomes), as an operand's slot is numbered,
// or i's place (ssa.Func's SlotAt).
func (c *core) liveSlot(i int) int {
	if h, ok := c.regHome(i); ok {
		return c.f.Locals + h
	}
	return c.f.SlotAt(i)
}

// ownSlot reports whether v, a state's value of slot i, is the slot's own
// where Go writes the frame from the state (an exit to Go, a native call's
// state Go expands): its load, unchanged -- but not that of a register the
// code keeps in a home (layRegHomes), which the frame Go writes, the
// interpreter's, has in its window, where the code does not keep it.
func (c *core) ownSlot(v *ssa.Value, i int) bool {
	if v.Op != ssa.OpLoadSlot || v.Aux != i {
		return false
	}
	_, homed := c.regHome(i)
	return !homed
}

// regHome is where register slot's home is, in slots past the frame's
// operands' first (layRegHomes), if it has one.
func (c *core) regHome(slot int) (int, bool) {
	if slot < len(c.regHomes) && slot >= 0 && c.regHomes[slot] >= 0 {
		return int(c.regHomes[slot]), true
	}
	return 0, false
}

// valuesEnd is how many slots the code's values take past the frame's
// operands' first: its operands, loops' slots, homes and inlined frames.
func (c *core) valuesEnd() int {
	n := c.f.StackSize
	if c.f.Loops {
		n = max(n, c.f.LoopsEnd-c.f.Locals)
	}
	if c.f.HomesEnd != 0 {
		// The homes of the objects it does not make, which its exits write
		// there (ssa's escape.go).
		n = max(n, c.f.HomesEnd-c.f.Locals)
	}
	if c.f.InlineCallsEnd != 0 {
		// The inlined frames native calls are made from, whose callees'
		// windows are past them (ssa.Func's InlineCallsEnd).
		n = max(n, c.f.InlineCallsEnd-c.f.Locals)
	}
	return n
}

// inlineOnly says that all of valuesEnd's slots are inlined frames': each of
// its other kinds is asked for here as it is there.
func (c *core) inlineOnly() bool {
	return c.f.StackSize == 0 && !c.f.Loops && c.f.HomesEnd == 0
}

// frameSize is how many slots the frame Go enters takes in the VM's stack,
// from its window: all its registers, its scratch slots, and pastStack.
func (c *core) frameSize() int { return c.f.FrameLocals + c.f.Scratch + c.pastStack() }

// callFrameSize is how many slots the frame a native call enters takes,
// from its window: its parameters (callRegs), its scratch slots, and
// pastStack.
func (c *core) callFrameSize() int { return c.callRegs() + c.f.Scratch + c.pastStack() }

// windowSlots is how many slots register code's native call of site
// (ssa.CallSite's Window) writes to its callee's window, past the VM's
// stack's top: the function and the receiver, and from 2 the arguments
// the call gives there -- none of f.apply(x, arguments)'s, whose callee's
// parameters are written of the frame's arguments (windowForward).
func windowSlots(site *ssa.CallSite) int {
	switch {
	case site.Forward:
		return 2
	case site.Accessor != ssa.AccessorNone:
		return 2 + site.Argc
	}
	return 2 + windowArgc(site)
}

// windowPastCallee reports whether a native call's window of n slots
// (windowSlots) may reach past what its callee's call entry raises the
// VM's stack's high water to: never past a site's callee's parameters
// (ssa.CallSite's Params), nor past those of a callee that keeps its
// arguments (FrameArgs), whose argument area holds as many as its context
// does (abi.MaxGoArgs). A callee none of the sites is (generic) is
// weighed at run time, by its link's parameters (genWindowSetup).
func windowPastCallee(sites []*ssa.CallSite, n int) bool {
	for _, t := range sites {
		if n > t.Params && !(t.FrameArgs && n-2 <= abi.MaxGoArgs) {
			return true
		}
	}
	return false
}

// capturedPastParams reports whether a register a call entry's cells take
// (cellsTake) is past the parameters of a frame a native call entered
// with them alone (ssa.Func's ParamsOnly): undefined at the start, which a
// cell made there holds, read from no slot.
func (c *core) capturedPastParams(reg int32) bool {
	return c.f.ParamsOnly && int(reg) >= c.f.Params
}

// callRegs is how many of its window's registers a frame a native call
// enters has: the parameters (ssa.Func's ParamsOnly), or, for code whose
// start reads them from the frame, all of them.
func (c *core) callRegs() int {
	if c.f.ParamsOnly {
		return c.f.Params
	}
	return c.f.FrameLocals
}

// recordAt is where a native call's frame record lies, in slots past the
// frame's operands' first (abi.CallState's RecordSlot): the first of the
// last four of pastStack, or abi.NoRecordSlot past the slots it can name.
func (c *core) recordAt() uint16 { return uint16(min(c.recordBase(), abi.NoRecordSlot)) }

// makesNativeCalls reports whether any of the calls kv lists may be made
// natively, its callee's window past the frame (nativeCallSite): their
// frame records lie in the two slots past the header (recordBase).
func (c *core) makesNativeCalls(kv []*ssa.Value) bool {
	for _, v := range kv {
		if v.Op != ssa.OpCall {
			continue
		}
		if sites := v.Calls(); len(sites) != 0 && nativeCallSite(sites[0]) {
			return true
		}
	}
	return false
}

// nativeCallSite reports whether a call of site may be made natively, its
// callee's window past the frame: not a call of Go nor an operation made
// in place (call's).
func nativeCallSite(site *ssa.CallSite) bool {
	return site.Go == 0 && !site.Literal && !site.Push && !site.Pop && !site.Alloc && !site.Receiver
}

// goCallOnly reports whether call v makes no native call: each of its
// sites a call of Go, or a push, a pop, an allocation, a literal or a
// receiver's call native code makes itself (nativeCallSite), none that
// resumes a generator's code natively (Gens) or calls in tail position.
// A loop whose calls are all such counts its budget in a register
// (findBudgets), stored back before each call of Go (goLeave).
func goCallOnly(v *ssa.Value) bool {
	sites := v.Calls()
	if len(sites) == 0 {
		return false
	}
	for _, s := range sites {
		if nativeCallSite(s) || len(s.Gens) != 0 || s.Tail {
			return false
		}
	}
	return true
}

// goEachCall reports whether call v, of Go alone (goCallOnly), calls Go
// each time it is made: a site of it is a call of Go, not an operation
// native code makes in place, which calls Go on its slow way alone.
func goEachCall(v *ssa.Value) bool {
	for _, s := range v.Calls() {
		if !s.Push && !s.Pop && !s.Alloc && !s.Literal && !s.Receiver {
			return true
		}
	}
	return false
}

// callSkipOf is how many inlined frames a native call of a function is
// made from (ssa.FrameState's Inline): its callee's depth is that many
// frames past the next (calleeDepth), as the interpreter's callee would
// run that many frames deeper.
func callSkipOf(s *ssa.FrameState) int { return s.InlineDepth() }

// callsAgain reports a call that may read its operands, and its state's
// values, after Go has had the registers: a call of Go, which Go may
// refuse, the call exiting after it; a push, whose growth is push's leaf,
// which may refuse it too (pushGrow); or a call
// whose pool Go fills, made again from its start (ssa.RefillsPools). What
// it reads lives across it, saved and restored (allocate's saves).
func callsAgain(v *ssa.Value) bool {
	if v.Op != ssa.OpCall || len(v.Calls()) == 0 {
		return false
	}
	c := v.Calls()[0]
	return c.Go != 0 || c.Push && c.Argc >= 1 || ssa.RefillsPools(v)
}

// savingCall reports a call that saves the registers live across it, and
// restores them after (allocate's saves): a native call, or a Math
// function's call of Go.
func savingCall(v *ssa.Value) bool {
	return v.Op == ssa.OpCall && v.Calls() != nil || v.Op == ssa.OpMathCall
}

// goesLive reports a value that is no call but whose operation calls Go out
// of line, saving what lives across it in registers (savesOf), as a call
// of Go does, and no other register (the backends' goLive): a cursor's
// close by Go (ssa.GoIterClose). Its saves are made as a call's, and what
// is read past it is not split, as past a call (useRec's slotFar): a split
// value's register is saved by no call. Otherwise it is no call to the
// allocation, which keeps the values live across it in registers as it
// would. Its saves also hold what ends at it, which its refusal's exit
// reads after Go has had the registers (saved's cold).
func goesLive(v *ssa.Value) bool {
	return v.Op == ssa.OpIterClosed && v.Index == 1 && exitKind(v.Aux) == abi.ExitHost
}

// remat reports a value an exit recomputes from its operands rather than
// reads from its location. A poll exits on a back-edge, after the phi moves
// and before the header runs again, so a box the header computed of a phi
// would still hold the last iteration's value; its operand, the phi, holds
// this one's.
// i32Boxed is the int32 a box of its conversion boxes, or nil: what an
// exit, and a box made again in code (materialize), make it of -- a loop
// header's state names it before the conversion is made (ssa's intPhis),
// and one only boxes use is made by none (findLazy).
func i32Boxed(v *ssa.Value) *ssa.Value {
	if v.Op == ssa.OpBoxF64 && v.Args[0].Op == ssa.OpI32ToF64 {
		return v.Args[0].Args[0]
	}
	return nil
}

// carriedWebs marks, by place among the groups' members (useRec's mid),
// the phis of the webs that loops carry unread, or is nil where there are
// none. A web is a loop's phis joined
// as each other's arguments, of two or more, every one in the same loops,
// whose other arguments are made outside the loop and come in along
// edges from outside it -- its entries' -- and which nothing in the loop
// reads but a member's phi: no operation, no branch, no phi of another
// web, only the frame states of its exits and calls. It is a frame's
// value a loop entered at two blocks carries round, unchanged: a local
// or this, loaded again at each entry -- an await's or a yield's
// resumption, an on-stack entry -- whose loads the loop's phis join.
//
// In one slot, the web's members' spill class's, it costs the loop
// nothing: only its entries' edges move into it. Weighed as other phis
// are, each member's cost in a slot counted the moves between it and the
// others round the loop, which in their shared slot are none, so that a
// web of 49 had kept its registers over a turn's counter of 48: an async
// function's loop entered at its await's resumption (microbench's
// async_busy), its counter's next value stored and loaded back every
// turn, the web's members in their slots at one block and in registers
// at the other, three stored and three loaded at its edges. A member is
// therefore put in the slot as it begins, as a heap's base is
// (memOperand). Members whose intervals meet, which no spill class joins,
// make no web.
func (c *core) carriedWebs(sc *scanState) []bool {
	f := c.f
	nf := f.NumValues()
	masks := c.loopMasks()
	// at is a phi's place among the groups' members (useRec's mid), which
	// indexes the webs' tables, or -1 for a value no web may hold.
	at := func(v *ssa.Value) int32 {
		if v.ID >= nf || v.Op != ssa.OpPhi || v.Type == ssa.Source || v.Type == ssa.Ptr || masks[v.Block.ID] == 0 {
			return -1
		}
		return sc.rec[v.ID].mid - 1
	}
	// A web joins two phis at least: none, none to find.
	pairs := false
	for _, b := range c.order {
		if masks[b.ID] == 0 || len(b.Values) == 0 || b.Values[0].Op != ssa.OpPhi {
			continue
		}
		for _, v := range b.Values {
			if v.Op != ssa.OpPhi {
				break
			}
			if at(v) < 0 {
				continue
			}
			for _, a := range v.Args {
				if a != v && at(a) >= 0 && masks[a.Block.ID] == masks[b.ID] {
					pairs = true
				}
			}
		}
	}
	if !pairs {
		return nil
	}
	// up is the webs' union-find, by place: 1 plus the parent, 0 for no
	// web's; size counts a root's members; bad marks a member that keeps
	// its web from being one.
	nm := len(sc.gm)
	up, size, bad := c.int32s(nm), c.int32s(nm), c.bools(nm)
	find := func(x int32) int32 {
		for up[x]-1 != x {
			up[x] = up[up[x]-1]
			x = up[x] - 1
		}
		return x
	}
	for _, b := range c.order {
		if masks[b.ID] == 0 {
			continue
		}
		for _, v := range b.Values {
			if v.Op != ssa.OpPhi {
				break
			}
			if k := at(v); k >= 0 {
				up[k], size[k] = k+1, 1
			}
		}
	}
	// read marks a's web, if a is a member, read in a block of mask m.
	read := func(a *ssa.Value, m uint64) {
		if k := at(a); k >= 0 && m&masks[a.Block.ID] != 0 {
			bad[k] = true
		}
	}
	for _, b := range c.order {
		m := masks[b.ID]
		if m == 0 {
			continue
		}
		if x := b.Control; x != nil {
			read(x, m)
		}
		for _, v := range b.Values {
			if v.Op != ssa.OpPhi {
				for _, a := range v.Args {
					read(a, m)
				}
				continue
			}
			kv := at(v)
			for i, a := range v.Args {
				if a == v {
					continue
				}
				pm := masks[b.Preds[i].ID]
				if ka := at(a); kv >= 0 && ka >= 0 && masks[a.Block.ID] == m {
					// Of v's web, which shares its slot unless their
					// intervals meet.
					if sc.intervalsOverlap(v.ID, a.ID) {
						bad[kv] = true
					}
					if x, y := find(kv), find(ka); x != y {
						up[y], size[x] = x+1, size[x]+size[y]
					}
					continue
				}
				if kv >= 0 && (masks[a.Block.ID]&m == m || pm&m == m) {
					// Made in the loop, or brought in round it.
					bad[kv] = true
				}
				// Read by another phi on an edge in a's loop.
				read(a, pm&m)
			}
		}
	}
	for k := range nm {
		if up[k] != 0 && bad[k] {
			bad[find(int32(k))] = true
		}
	}
	var carried []bool
	for k := range nm {
		if up[k] == 0 {
			continue
		}
		if r := find(int32(k)); !bad[r] && size[r] >= 2 {
			if carried == nil {
				carried = c.bools(nm)
			}
			carried[k] = true
		}
	}
	return carried
}

// memOperand reports whether v is only ever read as a memory operand: a
// typed code's heap's base or length, or a phi of them, which the heap's
// accesses compare and add where they are (amd64's heapAccess). Spilled,
// it costs its accesses no load of their own.
func memOperand(v *ssa.Value) bool {
	switch v.Op {
	case ssa.OpHeapBase, ssa.OpHeapLen:
		return true
	case ssa.OpPhi:
		return v.Type == ssa.Ptr
	}
	return false
}

// exactF64 reports whether x, a float64, is an integer's conversion, which
// is never NaN: a box of it needs no NaN made canonical.
func exactF64(x *ssa.Value) bool {
	switch x.Op {
	case ssa.OpI32ToF64, ssa.OpU32ToF64, ssa.OpBoolToF64:
		return true
	}
	return false
}

// argumentsOf reports whether array, an element store's object, is what
// an OpArrayOf of ssa.ArrayOfArguments found: an Array or an unmapped
// arguments object, never a typed array, whose elements are cells.
func argumentsOf(array *ssa.Value) bool {
	return array.Op == ssa.OpArrayOf && array.Index == ssa.ArrayOfArguments
}

// untyped reports whether an element's read or write v is of no typed
// array: its receiver known to be an Array (ssa.Value's Known), or found by
// an OpArrayOf of ArrayOfArguments.
func untyped(v *ssa.Value) bool { return v.Known || argumentsOf(v.Args[0]) }

// reusableOperands are the operands whose register the result may take at
// their last use. Integer operations read both before writing the result.
// SSE scalar arithmetic writes its first operand. The three-register
// arm64 instruction can overwrite either source, even for a quotient.
func (c *core) reusableOperands(v *ssa.Value) []*ssa.Value {
	switch v.Op {
	case ssa.OpKept:
		// The word has already been stored in the keep cell.
		return v.Args[1:]
	case ssa.OpAddI32, ssa.OpSubI32,
		ssa.OpAndI32, ssa.OpOrI32, ssa.OpXorI32,
		ssa.OpShlI32, ssa.OpSarI32, ssa.OpShrU32,
		ssa.OpMulI32, ssa.OpNotI32:
		return v.Args
	case ssa.OpAddI32Ov, ssa.OpSubI32Ov,
		ssa.OpDivI32, ssa.OpDivU32, ssa.OpRemI32, ssa.OpRemU32,
		ssa.OpClz32, ssa.OpNot, ssa.OpBoolToI32:
		if !c.localAMD64 {
			return v.Args
		}
	case ssa.OpAddF64, ssa.OpSubF64, ssa.OpMulF64, ssa.OpDivF64,
		ssa.OpMinF64, ssa.OpMaxF64:
		if !c.localAMD64 {
			return v.Args
		}
		return v.Args[:1]
	case ssa.OpNegF64, ssa.OpAbsF64, ssa.OpSqrtF64,
		ssa.OpFloorF64, ssa.OpCeilF64, ssa.OpTruncF64,
		ssa.OpRoundF64, ssa.OpSignF64, ssa.OpFroundF64:
		return v.Args
	}
	return nil
}

func remat(v *ssa.Value) bool {
	return v.Op == ssa.OpBoxF64 || v.Op == ssa.OpBoxBool || v.Op == ssa.OpConst
}

// held reports whether x, a box an exit makes again of its operand (remat),
// is in its own location at v, a call it is an operand of: live there, so
// that the call reads its word where it is, rather than boxing it again --
// four instructions for a number, each time a call writes it as an
// argument and again as a record.
//
// Not at a call a pool's refill may make again from its start
// (ssa.RefillsPools): Go fills the pool first, keeping the registers only
// of what lives past the call, which its state's values do, a box's
// operand among them, but not a box only the call reads.
func (c *core) held(x, v *ssa.Value) bool {
	if x.Op != ssa.OpBoxF64 && x.Op != ssa.OpBoxBool || c.isLazy(x) || ssa.RefillsPools(v) {
		return false
	}
	if _, ok := c.loc(x); !ok {
		return false
	}
	return slices.Contains(v.Args, x)
}

// scalar reports a value with no source: no shadow, and no slot its origin
// is.
func (c *core) scalar(x *ssa.Value) bool {
	o, static := c.origin.Of(x)
	return x.Shadow == nil && !(static && o >= 0)
}

// describe lists each value's location, in block order.
func (c *core) describe() string {
	out := ""
	for _, b := range c.order {
		for _, v := range b.Values {
			l, ok := c.loc(v)
			if r, sl, split := c.split(v); split {
				l = loc{reg: r, spill: sl}
			}
			switch {
			case c.isLazy(v):
				out += fmt.Sprintf("%v:lazy ", v)
			case !ok:
			case l.reg >= 0 && l.spill >= 0:
				out += fmt.Sprintf("%v:%s%d+spill%d ", v, map[bool]string{false: "r", true: "x"}[isFloat(v)], l.reg, l.spill)
			case l.reg >= 0 && isFloat(v):
				out += fmt.Sprintf("%v:x%d ", v, l.reg)
			case l.reg >= 0:
				out += fmt.Sprintf("%v:r%d ", v, l.reg)
			default:
				out += fmt.Sprintf("%v:spill%d ", v, l.spill)
			}
		}
	}
	return out
}

// isFloat reports a value's register class: true for floating point.
func isFloat(v *ssa.Value) bool { return v.Type == ssa.Float64 }

func hasResult(v *ssa.Value) bool { return v.Type != ssa.None }

// useRec is what allocate's uses read and write of a value: end, its last
// use's position; def, 1 plus the ID of the block defining it, or -1 for a
// value that needs no location, 0 for one not in the function; xhead, 1
// plus the index in xuses of its last use in another block, or 0; mid, 1
// plus its number among the phis' groups' members, or 0 (allocate's);
// slot, what a use of it uses instead (slotMade).
//
// hot is the last use's position but a call of Go's state's, which only its
// refusal reads (saved's cold).
//
// cost is what keeping the value in a spill slot costs (allocate's spill
// choice): its definition and each use that reads it -- an operand, a
// branch's control, a phi's argument at its edge, not a frame state, which
// only an exit reads -- each weighed by how often it runs, 16 to the power
// of the loops holding it (edgeWeights), at most math.MaxInt32.
//
// real is the last use's position but a frame state's: where the value's
// register may end if its slot is written as it is made (allocate's split).
type useRec struct {
	end, def, xhead, mid, hot, cost, real, start int32
	slot                                         uint8
}

// useRec's slot: a value made where needed or a BigInt's box, whose state
// slots use what it is made of.
const (
	slotMade = 1 << iota
	// slotFloat is no use's but the value's class: a floating-point
	// value's.
	slotFloat
	// slotFar marks a value that cannot be split (allocate's split): one
	// that a use but a frame state's reads in another block than its own,
	// or past a call after it that saves the registers (savingCall) or a
	// value whose operation calls Go out of line (goesLive), or as
	// an operand of a call that may read it again (callsAgain); or that
	// its own state reads.
	slotFar
)

// gmember is a member of allocate's phis' groups: of the member, group, 1
// plus its group's root or 0 for a root, end, its interval's, and weight,
// its heaviest edge's; of a root, start and last, the span of its members'
// intervals, and n of its members in the groups' pool from off, with
// room for room. Once the groups are made, a root's room counts its
// members not yet placed, end is 1 plus the register its first was
// given, or 0, and weight the heaviest of its members'.
type gmember struct {
	group, end, weight, start, last, off, n, room int32
}

// spillClasses are the classes of a phi and its arguments that may share
// one spill slot: root gives a value's class's root's value ID, or -1 for
// a value in none of more than one value. The groups (allocate)
// join a phi and an argument only where no intervals of theirs meet, as
// their register is to be one; a slot asks less: that no two of a class
// are live at once, as V8's allocator merges the spill ranges of a phi and
// its inputs where their uses' intervals, holes and all, do not meet. An
// interval spans every position from a value's first to its last; a
// large function's values of one variable meet each other's there --
// one live on a loop's exit, another on the path past the loop -- and its
// phis had each been given a slot of its own, every edge a move between
// two slots: Octane zlib's largest function, 70% of its code.
//
// Two values of a strict SSA function are live at once only if one's
// definition dominates the other's and it is live there (Budimlić et
// al.), and a class is joined to another only where no value of either is
// live at the definition of one of the other's that it dominates: with
// each class's values in the order of the dominator tree's walk, the two
// lists merged and walked with a stack of the values that dominate the
// one met, each is checked against the nearest of the other class's on
// the stack alone -- one further up live where it is would be live at
// that nearest one's definition too, which its class proved not
// (Boissinot et al.'s check of two classes). A value is live at a
// position of block b where it is live into b or made in b before it,
// and live out of b or used in b after it (xuse's at); at a phi's, b's
// start, where it is live into b, the other phis of b each live there.
// The pairs are pairs of members (allocate's mem), a phi's and an
// argument's of the same class of register.
//
// Nothing is made until the scan first asks for a member's class (root).
// Then the pairs' components -- the values one value's pairs reach -- are
// found, and those two of whose members are live at once (prepare); the
// rest, nine in ten in Octane, are a class each. A component with two
// members live at once has its classes made when one of its values is
// first asked for (make), its pairs taken in the order of all, so that its
// classes are the ones every pair makes. Made for every pair up front, the
// classes had made the allocator's hints four to six times as long
// (Octane's Mandreel, zlib).
type spillClasses struct {
	c     *core
	rec   []useRec
	iv    []interval
	pos   []int
	start []int
	xuses []xuse
	live  blockSets
	// mem and pairs, copied: allocate takes their room for other tables
	// before the scan asks.
	mem, pairs []int32
	// The components, made at the first value asked for (prepare): comp
	// is, by member, its component's root, or -1 for a member of no pair;
	// dirty marks a root of a component two of whose members are live at
	// once, whose classes the merges make (make), done one whose are
	// made. By member: its definition's block and position, whether it
	// is a phi; rootOf, the root of its class in a dirty component, or -1.
	ready, merging   bool
	comp, rootOf     []int32
	dirty, done, phi []bool
	pre, post        []int
	blk, at          []int32
	// The merges' tables (startMerging), made at the first dirty
	// component asked for: cpairs, from cat[root] to cat[root+1], each
	// component's pairs in their order; by member, its key and end; the
	// classes' lists, n of a root's members from off in pool -- room for
	// room -- or, for n 0, the root alone; and parent, the nearest of its
	// class's members whose definition dominates its own, or -1: the
	// class's dominance forest.
	cat, cpairs          []int32
	keys, ends           valueSet
	off, n, room, parent []int32
	pool                 []int32
	used                 int
}

// newSpillClasses is the spill classes of pairs, members' (allocate's
// mem) by twos, each a phi's and an argument's of one class of register,
// which root makes as they are asked for.
func (c *core) newSpillClasses(rec []useRec, iv []interval, pos, start []int, xuses []xuse, live blockSets, mem, pairs []int32) *spillClasses {
	sc := &c.sc
	*sc = spillClasses{c: c, rec: rec, iv: iv, pos: pos, start: start, xuses: xuses, live: live}
	if len(pairs) == 0 {
		return sc
	}
	sc.mem, sc.pairs = c.int32s(len(mem)), c.int32s(len(pairs))
	copy(sc.mem, mem)
	copy(sc.pairs, pairs)
	return sc
}

// root is the value ID of the root of v's spill class, its component's
// classes made now if they are not, or -1 for a value of none: of no pair,
// or of a class of itself alone.
func (sc *spillClasses) root(v *ssa.Value) int {
	if sc.pairs == nil || v.ID >= len(sc.rec) {
		return -1
	}
	m := sc.rec[v.ID].mid - 1
	if m < 0 {
		return -1
	}
	if !sc.ready {
		sc.prepare()
	}
	r := sc.comp[m]
	if r < 0 {
		return -1
	}
	if !sc.dirty[r] {
		// A component none of whose members is live where another is
		// made: one class.
		return int(sc.mem[r])
	}
	if !sc.done[r] {
		sc.done[r] = true
		sc.make(r)
	}
	if r := sc.rootOf[m]; r >= 0 {
		return int(sc.mem[r])
	}
	return -1
}

// prepare makes the components, and finds those two of whose members are
// live at once, at the first value asked for.
//
// A component none of whose members is live where another is made is one
// class: every pair joins, as the merges (make) would, since each checks
// the union of two of its classes. In strict SSA, a value live where a
// value its definition dominates is made is live where each value between
// them is made, so a walk of the members in the dominator tree's order
// checks each only against the nearest of its component's above it: the
// top of its component's stack, the stack a chain of each member's
// nearest above it (up). A member that does not dominate the one met
// dominates none met after it, the walk having left its subtree, so the
// walk passes each once.
func (sc *spillClasses) prepare() {
	c, nm, pairs := sc.c, len(sc.mem), sc.pairs
	sc.ready = true
	// The components, by union-find.
	comp := c.int32s(nm)
	for i := range comp {
		comp[i] = -1
	}
	for p := 0; p < len(pairs); p += 2 {
		a, b := pairs[p], pairs[p+1]
		if comp[a] < 0 {
			comp[a] = a
		}
		if comp[b] < 0 {
			comp[b] = b
		}
		for comp[a] != a {
			c.steps++
			comp[a] = comp[comp[a]]
			a = comp[a]
		}
		for comp[b] != b {
			c.steps++
			comp[b] = comp[comp[b]]
			b = comp[b]
		}
		if a != b {
			comp[b] = a
		}
	}
	// What each member's definition is -- its block, its position, a
	// phi's its block's start -- and how many are in each block.
	sc.pre, sc.post = c.domOrder()
	pre := sc.pre
	sc.blk, sc.at, sc.phi = c.int32s(nm), c.int32s(nm), c.bools(nm)
	sc.rootOf, sc.dirty, sc.done = c.int32s(nm), c.bools(nm), c.bools(nm)
	nb := len(pre)
	count := c.int32s(nb)
	for i, id := range sc.mem {
		sc.rootOf[i] = -1
		r := comp[i]
		if r < 0 {
			continue
		}
		for comp[r] != r {
			c.steps++
			r = comp[r]
		}
		// Every member on the way points at the root now, so that no
		// member's way is walked twice: a loop's phis each joined to the
		// one before, a chain the pairs' links make in their order, had
		// been walked again from each of its members, n²/2 steps.
		for x := comp[i]; x != r; {
			c.steps++
			x, comp[x] = comp[x], r
		}
		comp[i] = r
		b := sc.rec[id].def - 1
		p := sc.pos[id]
		if sc.iv[id].v.Op == ssa.OpPhi {
			p, sc.phi[i] = sc.start[b], true
		}
		sc.blk[i], sc.at[i] = b, int32(p)
		count[b]++
	}
	// The members in the dominator tree's order with no comparison sort:
	// by block, the blocks in the walk's pre-order (each block's place in
	// it, among its 2nb ticks), and in their block by position, its phis
	// first.
	byPre := c.int32s(2 * nb)
	for b := range nb {
		byPre[pre[b]] = int32(b) + 1
	}
	first, total := c.int32s(nb), int32(0)
	for _, x := range byPre {
		if x > 0 {
			first[x-1], total = total, total+count[x-1]
		}
	}
	ord, fill := c.int32s(int(total)), c.int32s(nb)
	copy(fill, first)
	for i := range sc.mem {
		if comp[i] >= 0 {
			b := sc.blk[i]
			ord[fill[b]] = int32(i)
			fill[b]++
		}
	}
	at := sc.at
	var wide valueSet
	for b := range nb {
		seg := ord[first[b] : first[b]+count[b]]
		if len(seg) <= 32 {
			for j := 1; j < len(seg); j++ {
				x, k := seg[j], j
				for ; k > 0 && at[seg[k-1]] > at[x]; k-- {
					c.steps++
					seg[k] = seg[k-1]
				}
				seg[k] = x
			}
			continue
		}
		// A block of many: its members' positions and indexes in a word
		// each, sorted.
		if wide == nil {
			wide = c.words(int(total))
		}
		w := wide[:len(seg)]
		for j, x := range seg {
			w[j] = uint64(at[x])<<32 | uint64(x)
		}
		slices.Sort(w)
		for j := range seg {
			seg[j] = int32(uint32(w[j]))
		}
		c.steps += len(seg)
	}
	// The walk: top is, by root, 1 plus its stack's top, or 0; up, by
	// member, 1 plus the member below it on its stack, or 0.
	top, up := c.int32s(nm), c.int32s(nm)
	for _, v := range ord {
		c.steps++
		r := comp[v]
		t := top[r]
		for t != 0 && !sc.dominates(t-1, v) {
			t = up[t-1]
		}
		if t != 0 && !sc.dirty[r] && sc.liveAt(t-1, v) {
			sc.dirty[r] = true
		}
		up[v], top[r] = t, v+1
	}
	sc.comp = comp
}

// startMerging makes the merges' tables, at the first dirty component
// asked for: each component's pairs, in their order, and the members'
// keys, which order them as the dominator tree's walk meets their
// definitions, a block's phis first, and ends, the first key past the
// definitions each dominates: those of the blocks below its own in the
// tree, whose places in the walk's pre-order lie before its block's in
// the post-order, the walks sharing one clock, and those after it in its
// block.
func (sc *spillClasses) startMerging() {
	c, nm, pairs, comp := sc.c, len(sc.mem), sc.pairs, sc.comp
	sc.merging = true
	cat := c.int32s(nm + 1)
	for p := 0; p < len(pairs); p += 2 {
		cat[comp[pairs[p]]+1] += 2
	}
	for i := range nm {
		cat[i+1] += cat[i]
	}
	cpairs, fill := c.int32s(len(pairs)), c.int32s(nm)
	copy(fill, cat[:nm])
	for p := 0; p < len(pairs); p += 2 {
		r := comp[pairs[p]]
		cpairs[fill[r]], cpairs[fill[r]+1] = pairs[p], pairs[p+1]
		fill[r] += 2
	}
	sc.cat, sc.cpairs = cat, cpairs
	sc.keys, sc.ends = c.words(nm), c.words(nm)
	for i := range nm {
		if comp[i] >= 0 {
			b := sc.blk[i]
			sc.keys[i] = uint64(sc.pre[b])<<32 | uint64(sc.at[i])
			sc.ends[i] = uint64(sc.post[b]) << 32
		}
	}
	sc.off, sc.n, sc.room, sc.parent = c.int32s(nm), c.int32s(nm), c.int32s(nm), c.int32s(nm)
	for i := range sc.parent {
		sc.parent[i] = -1
	}
	sc.pool = c.int32s(4*nm + 64)
}

// dominates reports whether member a's definition dominates member b's.
func (sc *spillClasses) dominates(a, b int32) bool {
	ba, bb := sc.blk[a], sc.blk[b]
	if ba == bb {
		return sc.at[a] <= sc.at[b]
	}
	return sc.pre[ba] <= sc.pre[bb] && sc.post[bb] <= sc.post[ba]
}

// liveAt reports whether member a, whose definition dominates member b's,
// is live where b is made.
func (sc *spillClasses) liveAt(a, b int32) bool {
	return sc.liveAtDef(int(sc.mem[a]), sc.blk[a], sc.blk[b], sc.at[b], sc.phi[b])
}

// liveAtDef tests a value at the other definition, which comes later if
// both are in one block. Else the live-in set decides whether it reaches
// the other block at all.
func (sc *spillClasses) liveAtDef(id int, from, bb, p int32, phi bool) bool {
	rec := sc.rec
	cross := rec[id].xhead != 0
	if phi {
		if from == bb {
			return true
		}
		return cross && sc.live.has(int(bb), id, false)
	}
	if !(from == bb || cross && sc.live.has(int(bb), id, false)) {
		return false
	}
	if cross && sc.live.has(int(bb), id, true) {
		return true
	}
	if from == bb {
		// Used in its own block alone: its interval's end.
		return rec[id].end > p
	}
	for u := rec[id].xhead; u != 0; u = sc.xuses[u-1].next {
		sc.c.steps++
		if use := sc.xuses[u-1]; use.bid == bb && use.at > p {
			return true
		}
	}
	return false
}

// make makes the classes of a dirty component's pairs, in their order:
// each pair's two classes joined where no member of one is live where one
// of the other's that it dominates is made.
func (sc *spillClasses) make(r int32) {
	if !sc.merging {
		sc.startMerging()
	}
	c, keys, ends, root := sc.c, sc.keys, sc.ends, sc.rootOf
	off, n, room, parent := sc.off, sc.n, sc.room, sc.parent
	pairs := sc.cpairs[sc.cat[r]:sc.cat[r+1]]
	find := func(i int32) int32 {
		if r := root[i]; r >= 0 {
			return r
		}
		return i
	}
	// first is the index of the first of ms of key k or after.
	first := func(ms []int32, k uint64) int {
		lo, hi := 0, len(ms)
		for lo < hi {
			c.steps++
			m := int(uint(lo+hi) >> 1)
			if keys[ms[m]] < k {
				lo = m + 1
			} else {
				hi = m
			}
		}
		return lo
	}
	// nearest is the nearest of ms whose definition dominates v's, which
	// is none of them, or -1, where i is the index of the first of ms of
	// v's key or after.
	nearest := func(ms []int32, v int32, i int) int32 {
		if i--; i < 0 {
			return -1
		}
		x := ms[i]
		for x >= 0 && !sc.dominates(x, v) {
			c.steps++
			x = parent[x]
		}
		return x
	}
	var one [2]int32
	for p := 0; p < len(pairs); p += 2 {
		x, y := find(pairs[p]), find(pairs[p+1])
		if x == y {
			continue
		}
		if n[x] < n[y] {
			x, y = y, x
		}
		mx := sc.pool[off[x] : off[x]+n[x]]
		if n[x] == 0 {
			one[0] = x
			mx = one[:1]
		}
		my := sc.pool[off[y] : off[y]+n[y]]
		if n[y] == 0 {
			one[1] = y
			my = one[1:2]
		}
		// Each of y's members against the nearest of x's that dominates
		// it, and against those of x's it dominates with none of x's
		// between (a member one of those dominates is live where that one
		// is made, if v is where it is).
		clash := false
		for _, v := range my {
			i0 := first(mx, keys[v])
			if a := nearest(mx, v, i0); a >= 0 && sc.liveAt(a, v) {
				clash = true
				break
			}
			hi := ends[v]
			for i := i0; i < len(mx) && keys[mx[i]] < hi && !clash; i = first(mx, ends[mx[i]]) {
				clash = sc.liveAt(v, mx[i])
			}
			if clash {
				break
			}
		}
		if clash {
			continue
		}
		// x's list with room for y's, at the pool's end where it has
		// none.
		need := int(n[x]) + len(my)
		if n[x] == 0 {
			need++
		}
		if need > int(room[x]) {
			r := 2 * need
			if sc.used+r > len(sc.pool) {
				np := c.int32s(2*len(sc.pool) + r)
				copy(np, sc.pool[:sc.used])
				sc.pool = np
			}
			copy(sc.pool[sc.used:], mx)
			off[x], room[x] = int32(sc.used), int32(r)
			sc.used += r
			if n[x] == 0 {
				n[x] = 1
			}
		}
		ys := one[1:2]
		if n[y] != 0 {
			ys = sc.pool[off[y] : off[y]+n[y]]
		}
		// y's members put among x's, each its nearest dominator's child
		// and the parent of those of x's it is now nearest to: in order of
		// key, so that a member of y's below another of y's is put after
		// it.
		ms := sc.pool[off[x] : off[x]+n[x] : off[x]+room[x]]
		for _, v := range ys {
			i0 := first(ms, keys[v])
			ms = slices.Insert(ms, i0, v)
			parent[v] = nearest(ms, v, i0)
			hi := ends[v]
			for i := i0 + 1; i < len(ms) && keys[ms[i]] < hi; i = first(ms, ends[ms[i]]) {
				parent[ms[i]] = v
			}
			root[v] = x
		}
		n[x], n[y] = int32(len(ms)), 0
		root[x] = x
	}
}

// xuse is a use of a value in block b, another block than the value's
// (allocate), and next 1 plus the index of the value's use before it in
// another block, or 0.
type xuse struct {
	bid  int32
	next int32
	// at is the last position in bid that uses the value (spillClasses).
	at int32
}

// interval is a value's live range over the linear instruction numbering.
type interval struct {
	v          *ssa.Value
	start, end int
}

// spillDisp is the displacement of spill slot's word from the operands'
// register (the context's Stack): the frame keeps its spill slots past its
// values and its registers' homes (spillBase), each a slot of the VM's
// stack that holds the raw word, as V8's frame keeps its spill slots in
// the frame itself. Which of them hold a value at a call is the call's
// map's to say (abi.SafepointMap), as V8's safepoint table says it.
func (c *core) spillDisp(slot int) int32 {
	return int32(c.spillBase()+slot)*c.enc.ValueSize + c.enc.NumOffset
}

// spillRoom is the minimum number of spill slots in the edge move scheduler's
// reader table. A larger frame sizes the table to its actual slots.
const spillRoom = 256

// spillBase is where the frame's spill slots begin, in slots past its
// operands' first: past its values and its registers' homes -- laid with
// the homes (layRegHomes), where the code's every spill slot's address
// reads it.
func (c *core) spillBase() int {
	if c.spillAt != 0 {
		return c.spillAt - 1
	}
	return c.valuesEnd() + c.nRegHomes
}

// lvo is the displacement, from the level's base register (each backend's
// lvr), of a word of the level's own at off, as abi.Context lays it out --
// the words of its frame's header, its spill slots, the registers a call of
// Go saves, its keep cells and a native call's records -- as apart from
// the runtime's, which every level shares. One context per level holds
// both today, the level's base its context register.
func (c *core) lvo(off int32) int32 { return off }

// captured reports whether a slot is past the frame's locals: a captured
// binding, or the receiver.
func (c *core) captured(slot int) bool { return slot >= c.f.FrameLocals && slot < c.f.Locals }

// phiStep is one step of an edge's parallel move: park a value in the
// scratch register of its class (park), or move src into dst's location,
// from scratch when parked.
type phiStep struct {
	park, dst, src *ssa.Value
	parked         bool
}

// phiMove is a move phiSchedule orders, with its locations (locKey) and
// the next of the moves writing its destination and reading its source,
// plus 1.
type phiMove struct {
	dst, src     *ssa.Value
	dkey, skey   int32
	wnext, rnext int32
	done, parked bool
}

// locKey is v's location as an index, its class's apart: phiSchedule's
// readers'. It is -1 for a value with no location of its own, which no
// move waits for.
func (c *core) locKey(v *ssa.Value) int {
	l, ok := c.loc(v)
	if !ok || c.isLazy(v) {
		return -1
	}
	k := l.reg
	if k < 0 {
		k = 64 + l.spill
	}
	k *= 2
	if isFloat(v) {
		k++
	}
	return k
}

// pushMove adds move i to the heap h of moves that may be made.
func (c *core) pushMove(h []int32, i int32) []int32 {
	h = append(h, i)
	for k := len(h) - 1; k > 0; {
		p := (k - 1) / 2
		if h[p] <= h[k] {
			break
		}
		c.steps++
		h[p], h[k] = h[k], h[p]
		k = p
	}
	return h
}

// popMove takes the first of the moves in the heap h.
func (c *core) popMove(h []int32) (int32, []int32) {
	i, n := h[0], len(h)-1
	h[0] = h[n]
	h = h[:n]
	for k := 0; ; {
		l := 2*k + 1
		if l >= n {
			break
		}
		if r := l + 1; r < n && h[r] < h[l] {
			l = r
		}
		if h[k] <= h[l] {
			break
		}
		c.steps++
		h[k], h[l] = h[l], h[k]
		k = l
	}
	return i, h
}

// phiSchedule orders the parallel move of an edge's phi arguments into the
// phis' locations: a move once no pending move still reads its destination,
// and a cycle broken by parking one source in scratch.
//
// The order is that of passes over the pending moves, in the phis' order,
// each making every move it meets that no pending move waits on, a pass
// that makes none parking the value that blocks the first. Made so, a pass
// at a time, it had taken as many steps as moves for each pass and for
// each move made (its removal from the list), and a pass for each move of
// a chain listed against its order: n²/2 steps for a loop's n variables
// each given the one before's value. The passes are followed instead by
// what may be made, the moves no pending move waits on: those still ahead
// of the pass in one heap, those behind it, for the next pass, in another.
// A move becomes one when the last move reading its destination is made,
// or reads it from scratch: counted by location, and the moves found by
// location, so that telling takes no search.
func (c *core) phiSchedule(to *ssa.Block, idx int) []phiStep {
	sc := c.sched
	moves := sc.moves[:0]
	for _, phi := range to.Values {
		if phi.Op != ssa.OpPhi {
			break
		}
		if _, ok := c.loc(phi); !ok {
			continue // dead
		}
		src := phi.Args[idx]
		if !c.isLazy(src) && c.locAt(src) == c.locAt(phi) {
			continue
		}
		moves = append(moves, phiMove{dst: phi, src: src, dkey: int32(c.locKey(phi)), skey: int32(c.locKey(src))})
	}
	steps := sc.steps[:0]
	if len(moves) == 0 {
		sc.moves, sc.steps = moves, steps
		return steps
	}
	// By location: readers counts the pending moves that read it, their
	// source not parked; writers and reading are the first of the moves
	// that write it and of those that read it, plus 1, the rest linked
	// through the moves (wnext, rnext), the readers in the moves' order.
	// Locations of different classes never coincide: R10 is not X10.
	if n := 2 * (64 + max(spillRoom, c.spills)); len(sc.readers) < n {
		sc.readers, sc.writers, sc.reading = make([]int32, n), make([]int32, n), make([]int32, n)
	}
	readers, writers, reading := sc.readers, sc.writers, sc.reading
	c.steps += len(moves)
	for i := len(moves) - 1; i >= 0; i-- {
		m := &moves[i]
		if k := m.skey; k >= 0 {
			readers[k]++
			m.rnext, reading[k] = reading[k], int32(i)+1
		}
		if k := m.dkey; k >= 0 {
			m.wnext, writers[k] = writers[k], int32(i)+1
		}
	}
	// ahead are the moves that may be made past the pass's last, behind
	// those before it; first is the first pending; parked counts, by
	// class, the pending moves that read scratch.
	ahead, behind := sc.ahead[:0], sc.behind[:0]
	for i := range moves {
		if k := moves[i].dkey; k < 0 || readers[k] == 0 {
			ahead = append(ahead, int32(i))
		}
	}
	at, first, pending, progress := int32(-1), 0, len(moves), false
	var parked [2]int
	// free is a location no pending move reads any more: the moves that
	// write it may be made, in this pass if they are past its last.
	free := func(k int32) {
		for w := writers[k]; w != 0; w = moves[w-1].wnext {
			c.steps++
			if moves[w-1].done {
				continue
			}
			if w-1 > at {
				ahead = c.pushMove(ahead, w-1)
			} else {
				behind = c.pushMove(behind, w-1)
			}
		}
	}
	for pending > 0 {
		if len(ahead) > 0 {
			var i int32
			i, ahead = c.popMove(ahead)
			m := &moves[i]
			m.done, at, progress = true, i, true
			pending--
			if m.parked {
				parked[b2i(isFloat(m.src))]--
			} else if k := m.skey; k >= 0 {
				if readers[k]--; readers[k] == 0 {
					free(k)
				}
			}
			steps = append(steps, phiStep{dst: m.dst, src: m.src, parked: m.parked})
			continue
		}
		at = -1
		if progress {
			// The next pass.
			ahead, behind, progress = behind, ahead, false
			continue
		}
		// A pass made none: every move is blocked, so they form cycles.
		// Park the value that blocks the first move -- the one in its
		// destination -- in scratch, which frees that destination. Its own
		// move then reads scratch. The cycle unwinds before another needs
		// scratch.
		for moves[first].done {
			first++
		}
		k := moves[first].dkey
		for k >= 0 && reading[k] != 0 && (moves[reading[k]-1].done || moves[reading[k]-1].parked) {
			c.steps++
			reading[k] = moves[reading[k]-1].rnext
		}
		if k < 0 || reading[k] == 0 {
			panic("phi moves: blocked without a blocker")
		}
		blocker := moves[reading[k]-1].src
		// One scratch register per class: a second value parked while
		// another of its class still waits would overwrite it. A cycle
		// unwinds before the next needs scratch, so this cannot happen;
		// if it did, the function is refused, never miscompiled.
		cls := b2i(isFloat(blocker))
		if parked[cls] > 0 {
			panic("phi moves: scratch already holds a parked value")
		}
		steps = append(steps, phiStep{park: blocker})
		// A parked source is read from scratch, not its location.
		for r := reading[k]; r != 0; r = moves[r-1].rnext {
			c.steps++
			if o := &moves[r-1]; !o.done && o.src == blocker {
				o.parked = true
				parked[cls]++
				readers[k]--
			}
		}
		if readers[k] == 0 {
			free(k)
		}
	}
	for i := range moves {
		if k := moves[i].skey; k >= 0 {
			reading[k] = 0
		}
		if k := moves[i].dkey; k >= 0 {
			writers[k] = 0
		}
	}
	sc.moves, sc.steps, sc.ahead, sc.behind = moves[:0], steps, ahead[:0], behind[:0]
	return steps
}

// Compile compiles f for the architecture the program runs on, given the
// VM's value encoding: amd64 or arm64.
func Compile(f *ssa.Func, enc abi.Encoding) (*Code, error) {
	if runtime.GOARCH == "arm64" {
		return CompileARM64(f, enc)
	}
	return CompileAMD64(f, enc)
}

// Options are the switches a compile runs with, the package's variables
// (Annotate, CheckAllocations, TableExits, Timing) as Settings reads them,
// which a host sets for the process: a host compiling on another
// goroutine reads them where it prepares the compile, so that what it
// sets meanwhile is not read as it changes. A test passes its own
// (CompileWith, CompileAMD64With, CompileARM64With) rather than set the
// package's, which every other compile in the process reads.
type Options struct {
	// Nothing compares two, which have no equality function made for
	// them (internal/vm/layouteq.txt).
	_ [0]func()

	Annotate, CheckAllocations, TableExits bool
	// PoisonSpills is the package's PoisonSpills, for this compile.
	PoisonSpills bool
	// NarrowPools is the package's NarrowPools, for this compile.
	NarrowPools uint8
	// NoC2 has every loop poll as it would without its induction
	// variable's poll (c2Loop), and NoBudgetRegs every loop count its
	// budget in memory (budget): for a test's comparison.
	NoC2, NoBudgetRegs bool
	// CheckBudgets is the package's CheckBudgets, for this compile.
	CheckBudgets bool
	// CheckBroken has the code ask, where a call it made has returned to it
	// -- a native callee, the handlers, Go -- whether what it depends on
	// has broken (Code's Broken), and note where it has: a test's,
	// that every activation of such code under way leaves at the return.
	CheckBroken bool
	// Fill, if not 0, is filling between the code's pieces, for tests of jumps
	// farther apart than their program would have them (Code's Filled).
	Fill Filling
	// Timing is what the compile's phases are timed in (the package's
	// Timing), or nil.
	Timing *Times
}

// Settings are the switches the package's variables say now.
func Settings() Options {
	return Options{Annotate: Annotate, CheckAllocations: CheckAllocations, CheckBudgets: CheckBudgets, PoisonSpills: PoisonSpills, NarrowPools: NarrowPools, TableExits: TableExits, Timing: Timing}
}

// lap ends phase p of the compile, if it is timed (Options.Timing).
func (c *core) lap(p Phase) {
	if t := c.opts.Timing; t != nil {
		t.Lap(p)
		t.Steps[p] += int64(c.steps)
	}
	c.steps = 0
}

// recovered is a compile's panic, whose value is v, as the compile's
// error: the refusal it raised on purpose (UnmadeAtNativeExit), or else a
// crash (crash.Of), a bug, with the last value the emission had come to:
// the code laid after the blocks is past them all.
func (c *core) recovered(v any) error {
	if s, ok := v.(string); ok && s == UnmadeAtNativeExit {
		return fmt.Errorf("%w: %v", ErrUnsupported, v)
	}
	e := crash.Of(v)
	if c != nil && c.emitted != nil {
		x := c.emitted
		e.Value = fmt.Sprintf("%v, past %v = %v of b%d", e.Value, x, x.Op, x.Block.ID)
	}
	return e
}

// UnmadeAtNativeExit is why a compile is refused (ErrUnsupported) whose
// exit writes the frame itself -- where a description cannot say where a
// value is, or the exit goes on natively -- to a state that names an
// object escape analysis left unmade (noUnmadeAt).
const UnmadeAtNativeExit = "unmade object at a native exit"

// noUnmadeAt refuses the compile of an exit to state s that writes the
// frame itself, rather than leave it to Go from a description, where s
// names an object escape analysis left unmade: Go makes such objects of
// the slots the exits' descriptions and the call states' records name so
// (the VM's jitRegMaterialize, abi.RecordVirtual), never of a slot whose
// bits merely look like one's, and an exit that writes the frame itself
// names none, so that its object would be left unmade. No program the
// VM's tests and benchmarks run has met one: the marking such an exit
// would need -- its records' flag (abi.RecordVirtual) and its deferred
// slots' (exitDeferred) -- is left for one that does.
func (c *core) noUnmadeAt(s *ssa.FrameState) {
	for i, v := range s.All() {
		if v.Op == ssa.OpLoadSlot && v.Aux == i || c.captured(i) || v.Op != ssa.OpConst {
			continue
		}
		if _, _, ok := abi.IsVirtualWord(c.constWord(v.Const)); ok {
			panic(UnmadeAtNativeExit)
		}
	}
}

// TableExits has an exit that returns to Go leave its frame to Go to write
// from a description (abi.ExitDescriptor), as V8's deoptimizer reads a
// frame state's translation, rather than write it itself: the exit's code
// is a jump. It is a switch for tests to compare the two by.
var TableExits = true

// exitDescriptor describes the exit to state s of the given kind, its
// frame's locals and operands at the registers localsReg and stackReg, as
// exitThen's code writes it; or nil where a value is where a description
// cannot say, and the exit's code writes the frame itself.
//
// Its slots are its state's tree's (ssa's SlotNode), each node described
// once (exitNode) and shared by the descriptions of every state that has
// it, as the states share it.
func (c *core) exitDescriptor(s *ssa.FrameState, kind uint64, localsReg, stackReg uint8) *abi.ExitDescriptor {
	was := c.exitView
	c.exitView = true
	f := c.exitLayout()
	var rootOff uint32
	root, h := s.Tree()
	if root != nil {
		if len(c.exitNodes) < c.f.NumSlotNodes() {
			c.exitNodes = c.exitNodeList(c.f.NumSlotNodes())
		}
		x := c.exitNode(root, h, 0)
		if x.fail {
			c.exitView = was
			return nil
		}
		rootOff = x.off
	}
	var inlAt uint32
	var inlN uint16
	dKind := uint32(kind)
	if s.Inline != nil {
		// The callees' frames, appended to the frame's, or the run the
		// description before that wrote them made, if alike: the guards
		// of an instruction, and those of a callee's stretch, exit to one
		// state, and so to the same frames.
		at, n := c.exitInlines(s.Inline, kind, true)
		c.exitInlineLast = at
		inlAt, inlN = uint32(at), uint16(n)
		dKind = uint32(abi.ExitHost)
	}
	c.exitView = was
	if len(c.exitDescs) == cap(c.exitDescs) {
		c.exitDescs = make([]abi.ExitDescriptor, 0, max(min(2*cap(c.exitDescs), 32), 4))
	}
	c.exitDescs = c.exitDescs[:len(c.exitDescs)+1]
	d := &c.exitDescs[len(c.exitDescs)-1]
	*d = abi.ExitDescriptor{
		Kind:      dKind,
		PC:        uint32(s.PC),
		Depth:     uint32(s.Depth),
		Site:      int32(s.Site),
		Root:      rootOff,
		InlineAt:  inlAt,
		InlineN:   inlN,
		Frame:     f,
		LocalsReg: localsReg,
		StackReg:  stackReg,
	}
	return d
}

// reserveExitDescs has exitDescs room for n more descriptions, a block of
// n carved anew where the block it is in has less: the exits' stubs,
// emitted together, then take one block as long as they need, rather than
// blocks each twice the last, whose last is part unused. n is a size
// hint: a description it counts and that is not made leaves its room
// unused, and one it does not count gets a block of its own as usual.
// The blocks before stay, as the code keeps every description.
func (c *core) reserveExitDescs(n int) {
	if n > 0 && cap(c.exitDescs)-len(c.exitDescs) < n {
		c.exitDescs = make([]abi.ExitDescriptor, 0, n)
	}
}

// countMainGoStates is about how many calls of Go's states (goState) c's main
// blocks make, for expectGoStates before they are emitted.
func (c *core) countMainGoStates() int {
	n := 0
	for _, b := range c.order {
		for _, v := range b.Values {
			switch v.Op {
			case ssa.OpCall:
				cs := v.Calls()
				if len(cs) == 1 && (cs[0].Go != 0 || cs[0].Leaf != 0) {
					n++
				} else if len(cs) > 0 && cs[len(cs)-1].Generic && linkInSite(cs[len(cs)-1], c.enc) {
					n++
				}
			case ssa.OpMathCall:
				if c.enc.GoFast != 0 {
					n++
				}
			}
		}
	}
	return n
}

// expectGoStates says that about n calls of Go's states are made from here on:
// the block that follows a full one in goSlab has room for as many as are left
// of them. What the main blocks were expected to make and leave to the cold
// paths thus serves those.
func (c *core) expectGoStates(n int) { c.goLeft = n }

// exitInlRun is a run of the exit frame's Inlines that descriptions share
// (exitInlines): its hash h (exitInlHash), where it starts, at, and its
// length n, and next, 1 plus the index in exitInlRuns of the next of its
// chain, or 0.
type exitInlRun struct {
	h     uint64
	at, n int32
	next  int32
}

// exitInlHash is the hash of a run of inlined frames that exitInlines
// finds an equal run by, with FNV-1a's constants, a word at a time, over
// some of each frame's fields: runs of one hash are compared whole.
func exitInlHash(ins []abi.ExitInline) uint64 {
	var h uint64 = 14695981039346656037
	for i := range ins {
		e := &ins[i]
		h = (h ^ e.Closure ^ e.PC<<32 ^ e.Kind) * 1099511628211
		h = (h ^ uint64(e.Base) ^ uint64(e.Site)<<32 ^ e.Depth) * 1099511628211
	}
	return h
}

// exitInlRehash makes exitInlHead n chains, n a power of two, and puts
// every run of exitInlRuns in its chain again.
func (c *core) exitInlRehash(n int) {
	if cap(c.exitInlHead) < n {
		c.exitInlHead = make([]int32, n)
	}
	c.exitInlHead = c.exitInlHead[:n]
	clear(c.exitInlHead)
	mask := uint64(n - 1)
	for i := range c.exitInlRuns {
		b := c.exitInlRuns[i].h & mask
		c.exitInlRuns[i].next = c.exitInlHead[b]
		c.exitInlHead[b] = int32(i + 1)
	}
}

// exitInlines gives the inlined frames of a state whose innermost is
// inner their run in the exit frame's Inlines, outermost first, the
// innermost of kind kind and the others abi.ExitHost: where share, the run
// the description before wrote (exitInlineLast) if it is the same, else an
// equal run any description of the frame wrote, found by its hash
// (exitInlRuns), else a run appended, filled from its end up inner's
// parents, and, where share, added to the runs found so. A run not shared,
// a call's state's, is appended and never found.
func (c *core) exitInlines(inner *ssa.InlineState, kind uint64, share bool) (at, n int) {
	f := c.exitFrame
	for in := inner; in != nil; in = in.Parent {
		n++
	}
	at = len(f.Inlines)
	if l := c.exitInlineLast; share && l >= 0 && l+n == at {
		i, same := at, true
		for in := inner; in != nil; in = in.Parent {
			i--
			k := uint64(abi.ExitHost)
			if in == inner {
				k = kind
			}
			if f.Inlines[i] != c.exitInline(in, k) {
				same = false
				break
			}
		}
		if same {
			return l, n
		}
	}
	f.Inlines = slices.Grow(f.Inlines, n)[:at+n]
	i := at + n
	for in := inner; in != nil; in = in.Parent {
		i--
		k := uint64(abi.ExitHost)
		if in == inner {
			k = kind
		}
		f.Inlines[i] = c.exitInline(in, k)
	}
	if !share {
		return at, n
	}
	// An equal run written before, which the one just written gives way
	// to; else this one, found from here on.
	ins := f.Inlines[at : at+n]
	h := exitInlHash(ins)
	if len(c.exitInlHead) != 0 {
		b := h & uint64(len(c.exitInlHead)-1)
		for idx := c.exitInlHead[b]; idx != 0; idx = c.exitInlRuns[idx-1].next {
			r := &c.exitInlRuns[idx-1]
			if r.h == h && int(r.n) == n && slices.Equal(f.Inlines[r.at:r.at+r.n], ins) {
				f.Inlines = f.Inlines[:at]
				return int(r.at), n
			}
		}
	}
	if len(c.exitInlRuns)*2 >= len(c.exitInlHead) {
		c.exitInlRehash(max(2*len(c.exitInlHead), 16))
	}
	b := h & uint64(len(c.exitInlHead)-1)
	c.exitInlRuns = append(c.exitInlRuns, exitInlRun{h: h, at: int32(at), n: int32(n), next: c.exitInlHead[b]})
	c.exitInlHead[b] = int32(len(c.exitInlRuns))
	return at, n
}

// exitInline is in's entry in an exit frame's Inlines, of kind kind: its
// window where its slots lie (ssa.Func's SlotAt), and its arguments as far
// below that as theirs do.
func (c *core) exitInline(in *ssa.InlineState, kind uint64) abi.ExitInline {
	base, args := c.f.SlotAt(in.Base), in.Args
	if args != 0 {
		args = args&^math.MaxUint32 | uint64(base-c.f.SlotAt(in.Base-int(uint32(args))))
	}
	return abi.ExitInline{Closure: uint64(in.Closure), Callee: uint64(in.Callee), Locals: uint64(in.Locals), Args: args,
		ThisSlot: uint64(in.ThisSlot + 1), Kind: kind, PC: uint64(in.PC), Depth: uint64(in.Depth),
		Site: int64(in.Site), Base: int64(base)}
}

// exitNodeInfo is what exitNode found of a state's slots' node, by its
// ID: its node in the frame's Tree (off, 0 for none), or that a slot under
// it is where a description cannot say (fail).
type exitNodeInfo struct {
	off        uint32
	done, fail bool
}

// exitNode describes node nd of states' slots, of height h, whose first
// slot is base: once, the descriptions of every state that has it sharing
// what it made.
func (c *core) exitNode(nd *ssa.SlotNode, h, base int) *exitNodeInfo {
	x := &c.exitNodes[nd.ID()]
	if x.done {
		return x
	}
	x.done = true
	f := c.exitFrame
	at := len(c.exitKids)
	if h > 0 {
		m := nd.Mask()
		for _, kid := range nd.Kids() {
			k := bits.TrailingZeros64(m)
			m &= m - 1
			y := c.exitNode(kid, h-1, base+k<<(ssa.SlotShift*h))
			if y.fail {
				c.exitKids = c.exitKids[:at]
				x.fail = true
				return x
			}
			if y.off != 0 {
				c.exitKids = append(c.exitKids, y.off)
			}
		}
		x.off = c.exitTreeNode(c.exitKids[at:], false)
		c.exitKids = c.exitKids[:at]
		return x
	}
	// A leaf: the slots its values are written to, described.
	slots, words := len(f.Slots), len(f.Words)
	m := nd.Mask()
	for _, v := range nd.Vals() {
		i := base + bits.TrailingZeros64(m)
		m &= m - 1
		if !c.exitWritten(i, v) {
			continue
		}
		e := abi.ExitSlot{Slot: int32(c.f.SlotAt(i)), Origin: -1}
		var ok bool
		if b := bigKept(v); b != nil {
			// A BigInt's box, made of the BigInt unboxed, which a state
			// at a loop's header names before the box is made there.
			if e.Value, ok = c.exitBig(b); !ok {
				return c.exitNodeUndo(x, slots, words, at)
			}
		} else if v.Op == ssa.OpBoxObject {
			if e.Value, ok = c.exitValAt(v.Args[1], abi.ExitObjectReg, abi.ExitObjectSpill); !ok {
				return c.exitNodeUndo(x, slots, words, at)
			}
		} else if e.Value, ok = c.exitValue(v); !ok {
			return c.exitNodeUndo(x, slots, words, at)
		}
		if e.Value.Kind == abi.ExitConst {
			e.Value.N = c.exitWord(c.exitConstWord(v))
		}
		if len(f.Slots) >= len(c.exitHead) {
			c.exitRehash(max(64, 2*len(c.exitHead)))
		}
		hh := exitHash(&e) & uint64(len(c.exitHead)-1)
		k := c.exitHead[hh]
		for k != 0 && f.Slots[k-1] != e {
			k = c.exitNext[k-1]
		}
		if k == 0 {
			f.Slots = append(f.Slots, e)
			c.exitNext = append(c.exitNext, c.exitHead[hh])
			k = int32(len(f.Slots))
			c.exitHead[hh] = k
		}
		c.exitKids = append(c.exitKids, uint32(k-1))
	}
	x.off = c.exitTreeNode(c.exitKids[at:], true)
	c.exitKids = c.exitKids[:at]
	return x
}

// exitNodeUndo rolls back the entries a failed leaf exitNode added.
func (c *core) exitNodeUndo(x *exitNodeInfo, slots, words, at int) *exitNodeInfo {
	f := c.exitFrame
	for i := len(f.Slots) - 1; i >= slots; i-- {
		head, k := &c.exitHead[exitHash(&f.Slots[i])&uint64(len(c.exitHead)-1)], int32(i+1)
		for *head != k {
			head = &c.exitNext[*head-1]
		}
		*head = c.exitNext[i]
	}
	c.exitNext = c.exitNext[:slots]
	for _, w := range f.Words[words:] {
		delete(c.exitWords, w)
	}
	f.Slots, f.Words = f.Slots[:slots], f.Words[:words]
	c.exitKids = c.exitKids[:at]
	x.fail = true
	return x
}

// exitWritten reports whether an exit writes slot i, whose value in its
// state is v: not a captured binding's, in its cell, nor a slot's own load,
// which the frame has as it is (ownSlot) -- but a register the code keeps
// in a home, whose load the frame Go writes does not have in its window.
func (c *core) exitWritten(i int, v *ssa.Value) bool {
	return v != nil && !c.ownSlot(v, i) && !c.captured(i)
}

// exitTreeNode adds a node of entries to the frame's Tree, a leaf's or an
// inner node's, and returns its offset; 0, the empty node, for none.
func (c *core) exitTreeNode(entries []uint32, leaf bool) uint32 {
	if len(entries) == 0 {
		return 0
	}
	f := c.exitFrame
	if len(f.Tree) == 0 {
		f.Tree = append(f.Tree, 0)
	}
	off := uint32(len(f.Tree))
	f.Tree = append(f.Tree, uint32(len(entries))<<1|uint32(b2u(leaf)))
	f.Tree = append(f.Tree, entries...)
	return off
}

// exitHash is where e's chain is among exitHead's: a hash of all its
// fields.
func exitHash(e *abi.ExitSlot) uint64 {
	h := uint64(uint32(e.Slot)) | uint64(uint32(e.Origin))<<32
	h ^= (uint64(uint32(e.Value.N)) | uint64(e.Value.Kind)<<32 | b2u(e.Load)<<40) * 0x9E3779B97F4A7C15
	return (h * 0x9E3779B97F4A7C15) >> 32
}

// exitRehash makes n chains (a power of 2) of the frame's slot entries.
func (c *core) exitRehash(n int) {
	if cap(c.exitHead) < n {
		c.exitHead = make([]int32, n)
	}
	c.exitHead = c.exitHead[:n]
	clear(c.exitHead)
	for i := range c.exitFrame.Slots {
		h := exitHash(&c.exitFrame.Slots[i]) & uint64(n-1)
		c.exitNext[i], c.exitHead[h] = c.exitHead[h], int32(i+1)
	}
}

// exitLayout is what the code's descriptions share (abi.ExitFrame), made
// at the first.
func (c *core) exitLayout() *abi.ExitFrame {
	f := c.exitTables()
	if !c.exitLaid {
		c.exitLaid = true
		f.FrameLocals, f.ThisSlot, f.Locals = int32(c.f.FrameLocals), int32(c.f.ThisSlot), int32(c.f.Locals)
		f.CallRegs, f.Scratch, f.SpillBase, f.KeepBase = int32(c.callRegs()), int32(c.f.Scratch), int32(c.spillBase()), int32(c.keepBase())
		f.ValuesEnd, f.InlineOnly = int32(c.valuesEnd()), c.inlineOnly()
		f.RecordsBase, f.RecRefs, f.HeaderBase = int32(c.recordsBase()), int32(c.recRefs), int32(c.headerBase())
		f.RegHomes, f.Header, f.Enc, f.Kinds = c.regHomes, c.header, c.encoding(), c.f.Kinds
		f.SnapAt, f.Snapshot = int32(c.pastStack()), exact(c.snapshotRegs())
	}
	return f
}

// exitTables is the exits' frame (exitLayout) with its tables -- the
// slots, the tree, the constants, the inlined frames -- and, until the
// frame's layout is made, nothing else: the records' descriptions, decided
// before the layout is (decideRecords), add their constants to it.
func (c *core) exitTables() *abi.ExitFrame {
	if c.exitFrame == nil {
		c.exitFrame = &abi.ExitFrame{}
		c.exitInlineLast = -1
		if w := c.ws; w != nil {
			// The workspace's, kept from compile to compile.
			if w.exitWords == nil {
				w.exitWords = map[uint64]int32{}
			}
			clear(w.exitWords)
			c.exitWords = w.exitWords
			c.exitHead, c.exitNext = w.exitHeadBuf[:0], w.exitNextBuf[:0]
			c.exitInlHead, c.exitInlRuns = w.exitInlHeadBuf[:0], w.exitInlRunsBuf[:0]
			c.exitFrame.Slots, c.exitFrame.Tree, c.exitFrame.Words = w.exitSlotsBuf[:0], w.exitTreeBuf[:0], w.exitWordsBuf[:0]
			c.exitKids = w.exitKidsBuf[:0]
			c.exitFrame.Inlines = w.exitInlinesBuf[:0]
		} else {
			c.exitWords = map[uint64]int32{}
		}
	}
	return c.exitFrame
}

// encBytesEqual reports whether encodings a and b are the same, byte for
// byte: abi.Encoding is not comparable, so that the compiler makes it no
// equality function. Padding that differs between equal encodings only
// makes it say no, and the caller copies the encoding anew.
func encBytesEqual(a, b *abi.Encoding) bool {
	const sz = unsafe.Sizeof(abi.Encoding{})
	return bytes.Equal(unsafe.Slice((*byte)(unsafe.Pointer(a)), sz), unsafe.Slice((*byte)(unsafe.Pointer(b)), sz))
}

// encoding is the code's encoding, made once for what the code keeps --
// its exits' frame, its calls of Go -- to share: the workspace's copy
// (Workspace's encp) where the compile's encoding is the same, which the
// codes of its compiles share, else a copy of its own, which the
// workspace keeps for the next. Nothing writes a copy once made.
func (c *core) encoding() *abi.Encoding {
	if c.encp == nil {
		if c.ws != nil && c.ws.encp != nil && encBytesEqual(&c.enc, c.ws.encp) {
			c.encp = c.ws.encp
		} else {
			e := c.enc
			c.encp = &e
			if c.ws != nil {
				c.ws.encp = c.encp
			}
		}
	}
	return c.encp
}

// exitWord is the index of word w among the descriptions' constants
// (abi.ExitFrame's Words), added if it is not one.
func (c *core) exitWord(w uint64) int32 {
	f := c.exitTables()
	k, ok := c.exitWords[w]
	if !ok {
		k = int32(len(f.Words))
		f.Words = append(f.Words, w)
		c.exitWords[w] = k
	}
	return k
}

// recordsFit reports whether the context has room (abi.MaxRecords) for the
// records code that writes the frame at state s itself makes: one for each
// slot it names that the frame does not hold as it is.
func (c *core) recordsFit(s *ssa.FrameState) bool {
	if s.Len() <= abi.MaxRecords {
		return true
	}
	was := c.exitView
	c.exitView = true
	n := 0
	for i, v := range s.All() {
		if !(c.ownSlot(v, i) || c.captured(i)) {
			n++
		}
	}
	c.exitView = was
	return n <= abi.MaxRecords
}

// recordRoom panics, refusing the code, where the records of an exit to
// state s that writes the frame itself do not fit (recordsFit): one with no
// description (exitDescriptor), or a native write of the frame whose
// maker did not ask.
func (c *core) recordRoom(s *ssa.FrameState) {
	if !c.recordsFit(s) {
		panic(fmt.Errorf("%w: an exit's state of %d slots, more records than the context has room for", ErrUnsupported, s.Len()))
	}
}

// callRecord is how call v records a slot of its state (callState): the
// slot, its value x, whether the call writes its word (num) -- what a
// description cannot find where the caller's code keeps it -- and whether
// the word it writes may be a reference (ref).
type callRecord struct {
	slot int
	x    *ssa.Value
	// at is the spill slot the call writes the record's words to
	// (spillDisp; abi.CallRecord's At), -1 for none, and desc the index of
	// its description among the call scratch's records: before the flags,
	// so that the record has no padding hole an equality function compares
	// around (the VM's layout lock).
	at, desc int
	num, ref bool
	// big marks a BigInt's box, whose words the call makes of the BigInt
	// (bigKept), the box made or not.
	big bool
}

// readBeforeWrite recognizes a numeric update such as a[i] += x.
// Look back at most 32 values in this block, past quiet ones alone.
// A call, poll or other write could change the length or put a
// reference in the slot. The array may still share its backing
// store, which the write checks as usual.
func readBeforeWrite(before []*ssa.Value, store *ssa.Value) bool {
	for i := len(before) - 1; i >= 0 && i >= len(before)-32; i-- {
		v := before[i]
		if v.Op == ssa.OpElemRead && v.Args[0] == store.Args[0] && v.Args[1] == store.Args[1] {
			return v.Known
		}
		if !quiet(v) {
			return false
		}
	}
	return false
}

// indexStep recognizes a loop stepping a double by an integer. A
// numeric Array read in the peeled turn checked the incoming index
// before the loop could start. Adding or subtracting a small integer
// preserves integrality, even where the sum rounds. Keep the full
// unsigned bounds check on the converted index at each access.
func (c *core) indexStep(step *ssa.Value) {
	if step.Op == ssa.OpPhi {
		// a[i++] reads the phi, not its step. Find the back edge.
		if len(step.Args) != 2 {
			return
		}
		phi := step
		step = phi.Args[0]
		if step.Block != phi.Block {
			step = phi.Args[1]
		}
		if (step.Op != ssa.OpAddF64 && step.Op != ssa.OpSubF64) || step.Args[0] != phi {
			return
		}
	}
	phi := step.Args[0]
	if phi.Op != ssa.OpPhi || phi.Block != step.Block || len(phi.Args) != 2 {
		return
	}
	if _, ok := constIndex(step.Args[1]); !ok {
		return
	}
	for i, a := range phi.Args {
		if a == step {
			initial := phi.Args[1-i]
			if initial.Block == phi.Block {
				return
			}
			if c.useFlags[initial.ID]&readIndex == 0 {
				// In a peeled post-increment the checked index feeds
				// the step that reaches the loop, not the phi directly.
				if initial.Op != ssa.OpAddF64 && initial.Op != ssa.OpSubF64 {
					return
				}
				if _, ok := constIndex(initial.Args[1]); !ok {
					return
				}
				initial = initial.Args[0]
			}
			if initial.Block != phi.Block && c.useFlags[initial.ID]&readIndex != 0 {
				c.useFlags[phi.ID] |= wholeIndex
				c.useFlags[step.ID] |= wholeIndex
			}
			return
		}
	}
}

// constIndex is the index an element's key is where it is a constant
// number (ssa.OpConstF64) that is an integer in [0, 2**32), as index
// would find it as the code runs: tab[3]'s key had been converted and
// checked at every access.
func constIndex(key *ssa.Value) (uint64, bool) {
	if key.Op != ssa.OpConstF64 {
		return 0, false
	}
	f := math.Float64frombits(key.Const.Bits)
	if f != math.Trunc(f) || !(f >= 0 && f < 1<<32) {
		return 0, false
	}
	return uint64(f), true
}

// pushGrows reports whether a push of t's values, made natively, has its
// array grown by push's leaf where it has no room for them (mir's
// pushGrow): of as many values as a leaf's call takes.
func pushGrows(t *ssa.CallSite, enc abi.Encoding) bool {
	return t.Argc >= 1 && 2+t.Argc <= abi.MaxGoArgs && enc.LeafFast != 0
}

// genericMask is the link flags that have a generic call of site
// (ssa.CallSite's Generic) leave the function it finds to Go
// (genericCheck): one a generic call does not make (abi.LinkNotGeneric),
// and one that keeps its arguments (abi.LinkArgs) where the call cannot
// give them to it in its context -- a call that is not register code's,
// which writes no window to copy them from, or one of more arguments than
// the context holds. A forwarding call's arguments are its frame's, which
// its context holds (its checks of their count).
func genericMask(site *ssa.CallSite) uint64 {
	m := uint64(abi.LinkNotGeneric)
	if site.Window == 0 || !site.Forward && site.Argc > abi.MaxGoArgs {
		m |= abi.LinkArgs
	}
	return m
}

// throughCall reports whether sites, one call's, call their functions through
// Function.prototype.call (ssa.CallSite's Via), all of them where the first
// does: the call's state says one thing of every callee (abi.CallState's
// Through), which the quickjs_verify build checks here.
func throughCall(sites []*ssa.CallSite) bool {
	through := sites[0].Via != 0
	if verifyBudgets {
		for i := range sites {
			if (sites[i].Via != 0) != through {
				panic("mir: a call of functions through Function.prototype.call and of others")
			}
		}
	}
	return through
}

// genericVia reports whether site, a call's first, is a generic call
// through Function.prototype.call (ssa.CallSite's Generic and Via) of no
// function of its own: G.call(x, ...) at a site that met more than one G,
// register code's, G found by the call's receiver -- the realm's call its
// callee -- and called through its link (genericCheck), x its receiver,
// the rest its arguments, as a site of one G (Via) writes its window.
func genericVia(site *ssa.CallSite) bool {
	return site.Via != 0 && site.Generic && site.Callee == 0 && site.ByCode == 0 && site.Table == 0 && site.Window != 0 && site.Method && site.Argc >= 1
}

// windowCallees is, for register code's native call of sites (ssa.CallSite's
// Window) that leaves its function out of its callee's window, the
// function object each site's checks find, 0 for one checked by its code
// (abi.CallState's Callees); nil where the call writes the function to
// the window's register 0: a callee that reads it (ReadsFunction), any
// function past the sites (gen), a call through Function.prototype.call, a
// super(). A forwarding call, f.apply(x, arguments) (Forward), leaves f out
// as a plain call does its function: its sites are f's. describe is the
// same for the call's state: where the call writes the function and one of
// its sites constructs with a class that has no constructor of its own
// (Parent), the window holds the class it extends, and only the state
// names the class constructed.
func (c *core) windowCallees(site *ssa.CallSite, sites []*ssa.CallSite, gen bool) (callees, describe []uintptr) {
	if site.Window == 0 || gen || len(sites) == 0 || site.Via != 0 || site.Super {
		return nil, nil
	}
	written, pairs := false, 0
	for _, t := range sites {
		if t.Via != 0 || t.Super {
			return nil, nil
		}
		written = written || t.ReadsFunction
		if t.Parent != 0 {
			pairs++
		}
	}
	if written && pairs == 0 {
		return nil, nil
	}
	start, n := len(c.cs.callees), len(sites)+2*pairs
	c.cs.callees = slices.Grow(c.cs.callees, n)[:start+n]
	out := c.cs.callees[start : start+n : start+n]
	at := len(sites)
	for i, t := range sites {
		switch {
		case t.Parent != 0:
			out[i] = uintptr(at) | abi.CalleePair
			out[at], out[at+1] = t.Callee, t.Parent
			at += 2
		case t.ByCode == 0:
			out[i] = t.Callee
		default:
			out[i] = 0
		}
	}
	if written {
		return nil, out
	}
	return out, out
}

// callShape is how native call v's code describes its state (callState):
// the state ds it describes, the slots from skipLo up to skipHi the call
// writes straight where its callee has them, the window (ssa.CallSite's
// Window) and the first of the operands it records whole (-1 for none) --
// and whether its code describes one at all (made), which a call of Go, a
// literal, a push, a pop, a built-in's construction and a call that leaves
// at its stub do not. Each backend's call takes them from here, and the
// records are decided by them (decideRecords), so that the
// two cannot differ.
type callShape struct {
	made                             bool
	ds                               *ssa.FrameState
	skipLo, skipHi, window, operands int
	direct, win, generic, gen        bool
	sp, calleeSlot, ops              int
}

// shapeOf is v's callShape, a native call's (ssa.OpCall with sites).
func (c *core) shapeOf(v *ssa.Value) callShape {
	sites, s := v.Calls(), v.State
	var sh callShape
	if len(sites) == 0 {
		return sh
	}
	site := sites[0]
	sh.ds = s
	leftOut := v.LeftOut()
	if leftOut != nil {
		sh.ds = leftOut
	}
	if site.Go != 0 || site.Literal {
		return sh
	}
	sh.sp = s.Own() - s.Args
	sh.calleeSlot = sh.sp - site.Argc - 1
	var callee *ssa.Value
	if site.Accessor != ssa.AccessorNone || site.Super {
		sh.calleeSlot = sh.sp - site.Argc
	} else {
		callee = v.Args[len(v.Args)-site.Argc-1]
	}
	if !site.Alloc && !site.Receiver && c.enc.CallGo != 0 && (len(v.Args) <= abi.MaxGoArgs || windowGoCall(v, site)) {
		sh.generic = true
	}
	if callee != nil && site.Via != 0 && (len(sites) != 1 || site.Window == 0 && !c.operandsLive(s, sh.calleeSlot-1)) {
		return sh
	}
	sh.gen = sh.generic && leftOut == nil && site.Generic && (site.Via == 0 || genericVia(site)) && site.Pool == 0 && !site.Push && !site.Pop && !site.Alloc && !site.Receiver &&
		!site.Literal && (!site.Forward || site.Window != 0) && c.enc.ValueSize == 8 && c.enc.HintSlotSize == 32
	sh.direct, sh.ops = len(sites) == 1 && !sh.gen && !site.ArrowThis && !site.FrameArgs && !site.Forward && (site.ThisSlot < 0 || site.Method || site.Pool != 0 || site.Super || site.PlainThis), sh.calleeSlot
	if site.Method {
		sh.ops--
	}
	sh.direct = sh.direct && c.operandsLive(s, sh.ops)
	sh.win = site.Window != 0
	if sh.win {
		if !sh.generic {
			return sh
		}
		sh.direct = false
	}
	if site.Push || site.Pop || site.Alloc || site.Receiver {
		return sh
	}
	sh.made = true
	sh.window = site.Window
	sh.operands = -1
	if !sh.direct && !sh.win {
		sh.operands = sh.calleeSlot - 1
	}
	if site.Forward {
		sh.operands = sh.calleeSlot
	}
	if sh.direct {
		sh.skipLo, sh.skipHi = sh.ops, sh.sp
	}
	return sh
}

// callState describes state s of native call v (abi.CallState), as V8's
// deoptimization data does a call's: a record of every slot the frame does
// not hold as it is, which Go makes the frame from if the callee leaves
// native code (jit.ExpandCall). A value is where the caller keeps it: a
// constant; a spill slot -- one the allocator spilled, or one a register
// live past the call is saved to (savesOf); a keep cell; or a slot of the
// frame that held it on entry, which nothing writes while the call runs.
// The call writes the rest itself, those the records' returned say: a
// register's word dead past the call, or a value from a cell or a slot a
// closure may assign. No record is made of the slots from
// skipLo up to skipHi, which the call writes straight where its callee
// has them, and, where window is not 0 (ssa.CallSite's Window), of the
// window's registers v consumes (ssa.Value's Consumes). The slots from
// operands to the end of s's own (operands -1 for none), which the call
// copies to its callee, are recorded whole. It returns the records,
// references first, in the core's scratch (callScratch's out),
// which the next callState reuses.
func (c *core) callState(v *ssa.Value, s *ssa.FrameState, skipLo, skipHi, window, operands int) (*abi.CallState, []callRecord) {
	was := c.exitView
	c.exitView = true
	if len(c.callSlab) == cap(c.callSlab) {
		c.callSlab = make([]abi.CallState, 0, max(min(2*cap(c.callSlab), 32), 4))
	}
	// Each slot in a new slab is taken once and is already zeroed.
	c.callSlab = c.callSlab[:len(c.callSlab)+1]
	st := &c.callSlab[len(c.callSlab)-1]
	st.PC, st.Depth, st.Site = uint32(s.PC), uint32(s.Depth), int32(s.Site)
	st.RecordSlot, st.Frame = c.recordAt(), c.exitLayout()
	cs := c.cs
	rg, ok := c.decidedRecords(v)
	if !ok {
		// A call whose records were not decided with the others' (none
		// of the saves' calls): decided here, where it may write none.
		if c.opts.CheckAllocations {
			c.checkForeseen(v)
		}
		c.stateRecords(v, s, skipLo, skipHi, window, operands)
		if len(cs.refs) != 0 || slices.ContainsFunc(cs.rest, func(r callRecord) bool { return r.num }) {
			c.exitView = was
			panic(fmt.Errorf("%w: a call's records past those decided with the saves'", ErrLayout))
		}
		rg.lo, rg.wlo, rg.shared = int32(len(cs.records)), int32(len(cs.out)), cs.shared
		cs.records = append(append(cs.records, cs.refRecs...), cs.restRecs...)
		rg.hi, rg.whi = int32(len(cs.records)), int32(len(cs.out))
	} else if c.opts.CheckAllocations {
		c.checkDecidedRecords(v, s, skipLo, skipHi, window, operands, rg)
	}
	lo, hi := int(rg.lo), int(rg.hi)
	st.Records, st.Shared, st.RecRefs = cs.records[lo:hi:hi], rg.shared, uint16(rg.refs)
	if s.Inline != nil {
		// Made from an inlined frame: the frames it is in, which Go makes
		// in the contexts between its caller's and its callee's, the
		// innermost left at the call (abi.ExitCalled).
		if cs := v.Calls(); verifyDescribed && (len(cs) == 0 || !cs[0].FrameDescribed()) {
			panic(fmt.Sprintf("mir: %v describes the inlined frames it is made from, which ssa's FrameDescribed does not have", v))
		}
		at, n := c.exitInlines(s.Inline, abi.ExitCalled, false)
		st.InlineAt, st.InlineN = uint32(at), uint16(n)
		c.exitInlineLast = -1
	}
	c.calls = append(c.calls, st)
	// What lives past the call, and what its records are read from.
	c.askSaves(&st.Safepoint, v, st)
	c.exitView = was
	return st, cs.out[rg.wlo:rg.whi:rg.whi]
}

// callIndex is st's index among the code's call states (calls), which
// its call markers hold: the newest, as a call's state is made just before
// its call is laid.
func (c *core) callIndex(st *abi.CallState) int32 {
	for i := len(c.calls) - 1; i >= 0; i-- {
		if c.calls[i] == st {
			return int32(i)
		}
	}
	panic("mir: a call's state not among the code's")
}

// decideRecords decides once, after the saves and the keep cells, the
// records of each native call's state (stateRecords): what the call's
// description says of each slot, and which words the call writes itself,
// those no save, spill, constant or keep cell holds past it. The words it
// writes are in slots of the records' own, past the keep cells: a call's
// ref records in the first, from recordsBase on, which a collection reads
// while the callee runs (abi.CallState's RecRefs), its number-only records
// past the most ref records any call writes (recRefs), and no spill or
// save ever takes one of either. A record's slot is its
// call's alone while the call runs; each call's records begin again at
// the first. The emitter takes the records decided here (callState), as
// they are made from the same allocation: deciding them twice, once to
// size the frame inside the saves' loop and again as each call was
// emitted, had been two walks of every call's state.
func (c *core) decideRecords() {
	cs := c.cs
	for _, v := range c.savers {
		s, lo, hi, win, ops, ok := c.recordShape(v)
		if !ok {
			continue
		}
		c.stateRecords(v, s, lo, hi, win, ops)
		rg := recRange{v: v, lo: int32(len(cs.records)), wlo: int32(len(cs.out)), shared: cs.shared}
		refs, nums := 0, 0
		for i, r := range cs.refs {
			// A ref record's slot, numbered from the records' first.
			r.at, r.desc = refs, len(cs.records)+i
			refs++
			cs.out = append(cs.out, r)
		}
		for i, r := range cs.rest {
			if r.num {
				// Numbered from the number-only records' first, whose place
				// is known once every call's ref records are.
				r.at, r.desc = nums, len(cs.records)+len(cs.refRecs)+i
				nums++
				cs.out = append(cs.out, r)
			}
		}
		cs.records = append(append(cs.records, cs.refRecs...), cs.restRecs...)
		rg.hi, rg.whi, rg.refs = int32(len(cs.records)), int32(len(cs.out)), int32(refs)
		cs.ranges = append(cs.ranges, rg)
		c.recRefs, c.recNums = max(c.recRefs, refs), max(c.recNums, nums)
	}
	// Each written record's slot, past the spill slots (spillDisp's) and
	// the keep cells, for its description (At) and the emitter
	// (callRecord's at).
	first := c.recordsBase() - c.spillBase()
	for i := range cs.out {
		r := &cs.out[i]
		if r.ref {
			r.at += first
		} else {
			r.at += first + c.recRefs
		}
		cs.records[r.desc].At = int32(c.spillBase() + r.at)
	}
	if c.opts.CheckAllocations {
		c.checkRecordSlots()
	}
	if n := len(cs.ranges); n > 0 && cap(c.callSlab)-len(c.callSlab) < n {
		c.callSlab = make([]abi.CallState, 0, n)
	}
}

// recRange is where native call v's records, decided once
// (decideRecords), are in the call scratch's lists: their descriptions,
// in records from lo to hi; those the call writes itself, in out from wlo
// to whi; shared is the node of the frame's CallTree with the others, or 0.
type recRange struct {
	v                      *ssa.Value
	lo, hi, wlo, whi, refs int32
	shared                 uint32
}

// decidedRecords is where native call v's records decided by
// decideRecords are (recRange), if they were: found from the last call's,
// as the emitter meets the calls in the order they were decided.
func (c *core) decidedRecords(v *ssa.Value) (recRange, bool) {
	cs := c.cs
	n := len(cs.ranges)
	for k := range n {
		i := (c.recNext + k) % n
		if cs.ranges[i].v == v {
			c.recNext = i + 1
			return cs.ranges[i], true
		}
	}
	return recRange{}, false
}

// recordShape is the state native call v's code describes and how
// (callState's s, skipLo, skipHi, window and operands): its call's shape
// (shapeOf), or a generator's step or next, its own state whole; ok is
// false where its code describes none.
func (c *core) recordShape(v *ssa.Value) (s *ssa.FrameState, lo, hi, win, ops int, ok bool) {
	s, ops = v.State, -1
	switch {
	case v.Op == ssa.OpCall && len(v.Calls()) != 0 && v.Calls()[0].Go == 0:
		sh := c.shapeOf(v)
		if !sh.made {
			return nil, 0, 0, 0, 0, false
		}
		s, lo, hi, win, ops = sh.ds, sh.skipLo, sh.skipHi, sh.window, sh.operands
	case stepGens(v, c.enc) || genNexts(v, c.enc) || framesOperator(v):
	default:
		return nil, 0, 0, 0, 0, false
	}
	return s, lo, hi, win, ops, s != nil
}

// recordSpill is the spill slot (spillDisp) of record rec's words, which
// the call wrote (abi.CallRecord's At); a record whose words it did not
// write has none to read.
func (c *core) recordSpill(rec *abi.CallRecord) int {
	if rec.At < 0 {
		panic(fmt.Errorf("%w: a call's record it wrote no word of", ErrLayout))
	}
	return int(rec.At) - c.spillBase()
}

// stateRecords decides the records of native call v's state s (callState):
// cs's refs and rest, the records whose words the call writes or
// describes, and refRecs and restRecs, their descriptions, in the core's
// scratch; shared the records it takes with other calls (callOwnSlots). It
// writes nothing else.
func (c *core) stateRecords(v *ssa.Value, s *ssa.FrameState, skipLo, skipHi, window, operands int) {
	was := c.exitView
	c.exitView = true
	saves := c.savesOf(v)
	cs := c.cs
	cs.refs, cs.rest, cs.refRecs, cs.restRecs = cs.refs[:0], cs.rest[:0], cs.refRecs[:0], cs.restRecs[:0]
	cs.shared = 0
	at := recordsOf{v: v, saves: saves, callKeep: -1, skipLo: skipLo, skipHi: skipHi, window: window, operands: operands, own: s.Own()}
	if v.WritesKeepCell() {
		at.callKeep = v.Index
	}
	if callSharesSlots(s) {
		c.sharedStateRecords(at, s)
	} else {
		for i, x := range s.All() {
			c.slotRecord(&at, i, x)
		}
	}
	c.exitView = was
}

// recordsOf is what native call v's records of its state's slots are made
// with (stateRecords): the registers the call saves, the keep cell it
// writes its result to, or -1, and where the slots it treats apart are, up
// to the frame's own end.
type recordsOf struct {
	v                                               *ssa.Value
	saves                                           []saved
	callKeep, skipLo, skipHi, window, operands, own int
}

// sharedStateRecords is stateRecords of a state whose slots the calls
// share. What the body of its loop uses lies in the heap, callOwnSlots
// returning the walk that calls it: a function of its own, so that a call
// of a shorter state, which most are, allocates nothing here.
func (c *core) sharedStateRecords(at recordsOf, s *ssa.FrameState) {
	// The slots from apart up to own are what the call treats apart.
	apart := at.own
	if at.skipHi > at.skipLo {
		apart = min(apart, at.skipLo)
	}
	if at.window != 0 {
		apart = min(apart, at.window-1)
	}
	if at.operands >= 0 {
		apart = min(apart, at.operands)
	}
	shared := c.cs.sharedBuf[:0]
	for i, x := range c.callOwnSlots(s, apart, at.callKeep, &shared) {
		c.slotRecord(&at, i, x)
	}
	c.cs.sharedBuf = shared
	if len(shared) != 0 {
		c.cs.shared = c.callSharedNode(shared)
	}
}

// slotRecord adds to the call scratch the record of slot i, whose value is
// x, of the state at says, unless the frame holds it as it is or the call
// skips it.
func (c *core) slotRecord(at *recordsOf, i int, x *ssa.Value) {
	if c.ownSlot(x, i) || c.captured(i) ||
		i >= at.skipLo && i < at.skipHi || at.window != 0 && at.v.Consumes(i-(at.window-1)) {
		return
	}
	rec, r := abi.CallRecord{Slot: int32(c.f.SlotAt(i)), At: -1}, callRecord{slot: i, x: x, at: -1}
	if at.operands >= 0 && i >= at.operands && i < at.own {
		// The callee takes its word from the record.
		r.num, r.big = true, bigKept(x) != nil
	} else {
		c.stateRecord(&rec, &r, at.saves, at.callKeep)
	}
	cs := c.cs
	if r.num && (r.big || recordHoldsRef(x)) {
		// A word that may name an object of the engine heap: among the
		// call's first slots, which the collector reads while the callee
		// runs (abi.CallState's RecRefs).
		r.ref = true
		cs.refs, cs.refRecs = append(cs.refs, r), append(cs.refRecs, rec)
	} else {
		cs.rest, cs.restRecs = append(cs.rest, r), append(cs.restRecs, rec)
	}
}

// recordHoldsRef reports whether the word a native call writes of x, a value
// of its state, may name an object of the engine heap: any but a number's, a
// boolean's or a constant's that names none.
func recordHoldsRef(x *ssa.Value) bool {
	switch x.Op {
	case ssa.OpBoxF64, ssa.OpBoxBool:
		return false
	}
	switch x.Type {
	case ssa.Float64, ssa.Bool, ssa.Int32:
		return false
	}
	return true
}

// stateRecord completes rec, a native call's record of a slot of its state
// that says no place yet, and r, which says the slot and its value: where
// the value's word is, or that the call writes it, for want of a place that
// holds it past the call. saves are those the call saves, and callKeep the
// keep cell it writes its result to, or -1.
func (c *core) stateRecord(rec *abi.CallRecord, r *callRecord, saves []saved, callKeep int) {
	x := r.x
	if b := bigKept(x); b != nil {
		// Its word is made of the BigInt unboxed, where that lies in memory
		// past the call.
		if l, ok := c.callBig(b, saves); ok {
			rec.Num = l
		} else {
			r.num, r.big = true, true
		}
		return
	}
	if l, ok := c.callWord(x, saves, callKeep); ok {
		rec.Num = l
	} else {
		r.num = true
	}
}

// finishCalls gives the code's calls' records, window callees and Go-call
// argument lists arrays of their own, as long as all the calls hold: they
// are built in the workspace, as a call's state's address is in the code but
// not its slices'. The calls' own lists are counted, not the workspace's: a
// generator's call is laid once for each function its site met, each a call
// of its own state with the records decided once for them all.
//
// Each has a map of what is live where it is made (safepointAt), by
// which alone a collection visits the frame's spill slots and the registers
// saved: a compile that made one without is refused, not run.
func (c *core) finishCalls() {
	if c.opts.PoisonSpills {
		c.checkMaps()
		c.checkQuiet()
	}
	nrec, ncallee, narg := 0, 0, 0
	for _, st := range c.calls {
		if st.Safepoint == nil {
			panic(fmt.Errorf("%w: a native call, at %d, with no map of what is live", ErrLayout, st.PC))
		}
		if c.opts.PoisonSpills {
			c.checkRecordsLive(st)
		}
		nrec += len(st.Records)
		ncallee += len(st.Callees)
	}
	for _, st := range c.goCalls {
		if st.Safepoint == nil {
			panic(fmt.Errorf("%w: a call of Go, %#x, with no map of what is live", ErrLayout, st.Op))
		}
		narg += len(st.Args)
	}
	records, callees, args := listRoom[abi.CallRecord](nrec), listRoom[uintptr](ncallee), listRoom[abi.GoCallArg](narg)
	for _, st := range c.calls {
		st.Records, records = ownList(records, st.Records)
		st.Callees, callees = ownList(callees, st.Callees)
	}
	for _, st := range c.goCalls {
		st.Args, args = ownList(args, st.Args)
	}
}

// listRoom is an array for n elements, nil for none.
func listRoom[T any](n int) []T {
	if n == 0 {
		return nil
	}
	return make([]T, n)
}

// ownList copies list to the start of room, and returns the copy and the
// room past it: nil for an empty list, which would otherwise keep the
// workspace's buffer it was sliced from alive with the code. It panics where
// the room is too short, for Go would write a frame from a cut list as from
// a whole one, the registers past the cut left as they were.
func ownList[T any](room, list []T) (own, rest []T) {
	n := len(list)
	if n == 0 {
		return nil, room
	}
	if n > len(room) {
		panic("mir: a call's list past the room counted for it")
	}
	copy(room, list)
	return room[:n:n], room[n:]
}

// goState describes a call of Go, op, with Go's result to keep cell keep
// (abi.GoCallState) -- for a call (ssa.GoCall), the PC and depth of v's
// state -- and its operands args, each where the code keeps it as the call
// starts, as an exit's description does (exitDescriptor), the registers
// the call's routine saves (goSaving) among them. It reports which
// operands the call writes itself: those a description cannot find, in
// a list of the core's (goWritten) that the next goState reuses.
func (c *core) goState(op uint64, keep int, v *ssa.Value, args []*ssa.Value) (*abi.GoCallState, []bool) {
	if len(c.goSlab) == cap(c.goSlab) {
		c.goSlab = make([]abi.GoCallState, 0, max(min(2*cap(c.goSlab), 32), 4, c.goLeft))
	}
	c.goLeft--
	c.goSlab = c.goSlab[:len(c.goSlab)+1]
	st := &c.goSlab[len(c.goSlab)-1]
	// As in callState, the slab gives us a fresh zeroed slot.
	st.Op, st.Keep = op, c.keepSlot(keep)
	st.Enc, st.Frame = c.encoding(), c.exitLayout()
	if v != nil && (ssa.GoOp(op&0xff) == ssa.GoCall || ssa.GoOp(op&0xff) == ssa.GoHost ||
		ssa.GoOp(op&0xff) == ssa.GoHas && op>>abi.GoOpIndexShift == ssa.HasPrivate) {
		// A call's, an instruction's Go makes on the frame (GoHost), or a
		// private member's presence, whose site Go teaches: the
		// instruction Go finds at the PC.
		st.SetsPC, st.PC, st.Depth = true, uint32(v.State.PC), uint32(v.State.Depth)
		if in := v.State.Inline; in != nil {
			// Inside an inlined callee: its instruction, which Go makes
			// without a frame or not at all.
			st.Inline, st.InlinePC = in.Closure, in.PC
		}
		if s := v.Calls(); len(s) != 0 && (s[0].Operate || s[0].Compare) {
			// Its conversion's frame, one past the frames it is made from:
			// below the limit, not at it, which leaves the room a Date's
			// second method's takes past it.
			if n := 1 + v.State.InlineDepth(); c.f.GenEntry || c.f.FrameLevels < n {
				st.Room = uint8(n)
			}
		}
	}
	if v != nil && v.State != nil && (ssa.GoOp(op&0xff) == ssa.GoClosure || ssa.GoOp(op&0xff) == ssa.GoClose) {
		// A closure's or a scope's end: the instruction at the PC, which
		// Go makes on a register frame whose captured registers are its
		// slots as the interpreter makes it there (the VM's
		// jitRegFrameWhole).
		st.SetsPC, st.PC, st.Depth = true, uint32(v.State.PC), uint32(v.State.Depth)
	}
	if v != nil && ssa.GoOp(op&0xff) == ssa.GoLeaf && len(v.Calls()) == 1 {
		// The leaf the call checked it calls, which Go takes from here,
		// and whether anything reads its result.
		st.Leaf, st.Unused, st.Give, st.Reuse = v.Calls()[0].Leaf, v.Calls()[0].Unused, v.Calls()[0].Give, v.Calls()[0].Reuse
	}
	if v != nil && v.State != nil && !st.SetsPC {
		// Any other call's place, for the heap profiler alone (abi.GoCallState's
		// PC): what the call allocates is allocated there.
		st.PC = uint32(v.State.PC)
		if in := v.State.Inline; in != nil {
			st.InlinePC = in.PC + 1
		}
	}
	c.goCalls = append(c.goCalls, st)
	if len(args) == 0 {
		return st, nil
	}
	if cap(c.goWritten) < len(args) {
		c.goWritten = make([]bool, len(args))
	} else {
		c.goWritten = c.goWritten[:len(args)]
		clear(c.goWritten)
	}
	written := c.goWritten
	start := len(c.cs.goArgs)
	c.cs.goArgs = slices.Grow(c.cs.goArgs, len(args))[:start+len(args)]
	st.Args = c.cs.goArgs[start : start+len(args) : start+len(args)]
	for i, x := range args {
		a, ok := c.goArgOf(x)
		if !ok {
			written[i], a = true, abi.GoCallArg{}
		}
		st.Args[i] = a
	}
	return st, written
}

// goArgOf is where Go finds operand x of a call of Go (abi.GoCallArg), as
// an exit's description finds a slot's value (exitValue, exitSource), as
// offsets: or false, where it cannot say.
func (c *core) goArgOf(x *ssa.Value) (abi.GoCallArg, bool) {
	var a abi.GoCallArg
	l, ok := c.exitValue(x)
	if !ok {
		return a, false
	}
	switch l.Kind {
	case abi.ExitConst:
		a.Kind, a.Word = abi.GoArgConst, c.exitConstWord(x)
	case abi.ExitReg:
		// In a register, which the call's routine saved past the frame's
		// end (savingCall).
		a.Kind, a.At = abi.GoArgWord, abi.FrameOffset(c.snapshotWordDisp(int(l.N), false))
	case abi.ExitSpill:
		a.Kind, a.At = abi.GoArgWord, abi.FrameOffset(c.spillDisp(int(l.N)))
	case abi.ExitF64Reg:
		a.Kind, a.At = abi.GoArgF64, abi.FrameOffset(c.snapshotWordDisp(int(l.N&31), true))
	case abi.ExitF64Spill:
		a.Kind, a.At = abi.GoArgF64, abi.FrameOffset(c.spillDisp(int(l.N)))
	case abi.ExitBoolReg:
		a.Kind, a.At = abi.GoArgBool, abi.FrameOffset(c.snapshotWordDisp(int(l.N&31), false))
	case abi.ExitBoolSpill:
		a.Kind, a.At = abi.GoArgBool, abi.FrameOffset(c.spillDisp(int(l.N)))
	default:
		return a, false
	}
	return a, true
}

// isRawHeapRef reports whether v is a guarded object, which a register or a
// spill slot holds without a tag: its Ref or its address
// (heapObject). Any other ssa.Ptr is typed code's heap's base or length.
func isRawHeapRef(v *ssa.Value) bool {
	if v == nil || v.Type != ssa.Ptr {
		return false
	}
	if v.Op != ssa.OpPhi {
		return pointerGuard(v.Op)
	}
	// What a phi joins is all of one kind: the first of it that is no phi
	// says which.
	var buf [8]*ssa.Value
	phis := append(buf[:0], v)
	for i := 0; i < len(phis); i++ {
		for _, a := range phis[i].Args {
			if a == nil || a.Op == ssa.OpPhi && slices.Contains(phis, a) {
				continue
			}
			if a.Op != ssa.OpPhi {
				return pointerGuard(a.Op)
			}
			phis = append(phis, a)
		}
	}
	return false
}

// coldEntry is a cold path (addCold, addColdFunc): one that is a closure, with
// the place it was appended at and what exitView was there, or, where fn is nil,
// the next of the emitter's items.
type coldEntry struct {
	fn            func()
	pos           int32
	atBlock, view bool
}

// lay emits p, a closure, as at its place.
func (c *core) lay(p coldEntry) {
	pos, atBlock, view := c.safePos, c.safeAtBlock, c.exitView
	c.safePos, c.safeAtBlock, c.exitView = int(p.pos), p.atBlock, p.view
	p.fn()
	c.safePos, c.safeAtBlock, c.exitView = pos, atBlock, view
}

// endPos is the place past the values of block b, where its control is read, and
// its edges start.
func (c *core) endPos(b *ssa.Block) int { return c.bstart[b.ID] + 1 + len(b.Values) }

// blockAtPos returns the SSA block containing linear-scan position p, or nil.
func (c *core) blockAtPos(p int) *ssa.Block {
	if p < 0 || len(c.order) == 0 || len(c.bstart) == 0 {
		return nil
	}
	// Mostly the place of the one before, or in its block.
	if at := c.mapBlock; at < len(c.order) && c.bstart[c.order[at].ID] <= p && (at+1 == len(c.order) || p < c.bstart[c.order[at+1].ID]) {
		return c.order[at]
	}
	lo, hi := 0, len(c.order)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		b := c.order[mid]
		if b.ID < len(c.bstart) && c.bstart[b.ID] <= p {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	c.mapBlock = lo
	return c.order[lo]
}

// keepIv is a stretch, from place start to end, that keep cell spill's word is
// read in.
type keepIv struct {
	start, end, spill int32
}

// wantedAt reports whether x, made before place p of block b, is read at p or
// later, past p where past is set: whether its location still holds it there.
// It asks what the spill slots are shared by (colorSpills, spillClasses),
// block by block, and not x's interval or its ranges, which may take in blocks
// x is not live in: a loop's, one that ends elsewhere, those past the eighth
// range, or every hole of a function too large to have them found
// (buildLiveRanges). There another value has the slot -- a cell's address, a
// number's bits -- and a map that named it would have a collection visit that.
func (c *core) wantedAt(x *ssa.Value, b *ssa.Block, p int, past bool) bool {
	sc := &c.sc
	r, at := &sc.rec[x.ID], int32(p)
	if past {
		at++
	}
	if x.Block == b {
		if x.Op != ssa.OpPhi && c.vpos[x.ID] >= p {
			return false
		}
		return r.end >= at || r.xhead != 0 && sc.live.has(b.ID, x.ID, true)
	}
	if r.xhead == 0 || !sc.live.has(b.ID, x.ID, false) {
		return false
	}
	if sc.live.has(b.ID, x.ID, true) {
		return true
	}
	return c.usedPast(x.ID, b.ID, at)
}

// keepCellIndex is the index of the keep cell s is the address of -- a
// keep's (OpKeep), or a call's result's (OpCallCell) -- or false: code
// reads such a cell at its offset from the frame's operands' register
// (keepDisp), with no register holding its address.
func keepCellIndex(s *ssa.Value) (int, bool) {
	if s == nil {
		return 0, false
	}
	if s.Op == ssa.OpKeep {
		return s.Index, s.Index >= 0
	}
	if s.Op == ssa.OpCallCell {
		w := s.Args[0]
		if w.Op == ssa.OpCall && w.Index >= 0 && w.IC != nil && len(w.IC.Calls) != 0 {
			return w.Index, true
		}
	}
	return 0, false
}

// isKeepCell reports whether s is the address of a context keep cell.
func isKeepCell(s *ssa.Value) bool {
	_, ok := keepCellIndex(s)
	return ok
}

// keptAt is the keep cell a spilled value kept in one is read from: the cell
// holds its word for as long as the value lives (colorKeeps), and has held it
// since before the spill slot, which was written from what was read there. A
// load of the slot waits for that write and it for the cell's.
// A call whose result nothing reads leaves the cell unwritten.
func (c *core) keptAt(v *ssa.Value) (int, bool) {
	if v.Op != ssa.OpKept {
		return 0, false
	}
	if w := v.Args[1]; w.Op == ssa.OpCall && (c.resultDropped(w) || len(w.Calls()) == 1 && w.Calls()[0].Unused) {
		return 0, false
	}
	return keepCellIndex(v.Shadow)
}

// slotIsValue reports whether frame slot o holds a tagged VM value (not a
// typed-code raw int32 or float64 slot).
func (c *core) slotIsValue(o int) bool {
	return c.f.Kinds == nil || o < 0 || o >= len(c.f.Kinds) || c.f.Kinds[o] == abi.SlotValue
}

// entrySlot reports whether frame slot o, which a value of a call's state
// was loaded from at entry, holds that value when the call's description
// reads it, the call made or Go expanding its state while the callee
// runs: nothing writes it while a call runs (stableSlot), and no
// instruction of the code writes it (ssa.Func's HoldsEntry), so that no
// poll's rehome (jit.Rehome), which writes the registers a loop
// reassigns, gives it another value -- a number copied before the loop,
// or boxed from it (const a = +p), pins no slot.
func (c *core) entrySlot(o int) bool {
	return c.f.HoldsEntry(o) && c.stableSlot(o) && c.slotIsValue(o)
}

// callWord is where a call's description finds the word of x, a value of
// its state, after the call (callState): a constant, the slot
// of the frame x was loaded from at entry where it holds it still
// (entrySlot), a keep cell other than callKeep -- which the call does
// not write -- or a spill or save slot.
func (c *core) callWord(x *ssa.Value, saves []saved, callKeep int) (abi.ExitLoc, bool) {
	if x.Op == ssa.OpLoadSlot && x.Type == ssa.Tagged && c.entrySlot(x.Aux) {
		return abi.ExitLoc{Kind: abi.ExitSlotWord, N: int32(x.Aux)}, true
	}
	if x.Op == ssa.OpBoxF64 && x.Args[0].Op == ssa.OpUnboxF64 && x.Args[0].Args[0].Op == ssa.OpLoadSlot {
		if ld := x.Args[0].Args[0]; ld.Type == ssa.Tagged && c.entrySlot(ld.Aux) {
			return abi.ExitLoc{Kind: abi.ExitSlotWord, N: int32(ld.Aux)}, true
		}
	}
	if x.Shadow != nil {
		if k, ok := keepCellIndex(x.Shadow); ok && k != callKeep {
			switch x.Op {
			case ssa.OpKept:
				if w := x.Args[1]; !(w.Op == ssa.OpCall && (c.resultDropped(w) || len(w.Calls()) == 1 && w.Calls()[0].Unused)) {
					return abi.ExitLoc{Kind: abi.ExitKeepWord, N: int32(c.keepSlot(k))}, true
				}
			case ssa.OpCall:
				if !c.resultDropped(x) && !(len(x.Calls()) == 1 && x.Calls()[0].Unused) {
					return abi.ExitLoc{Kind: abi.ExitKeepWord, N: int32(c.keepSlot(k))}, true
				}
			}
		}
	}
	if x.Op == ssa.OpBoxF64 || x.Op == ssa.OpBoxBool {
		// A box live past the call, which the call saves: its word is in
		// its save slot, which the call need not write as a record. The
		// save is found by the value, not by its register: a state uses
		// a box's operand, not the box (allocate's useState), so a box the
		// call does not read may have ended before it, and its register
		// be another's that the call saves: a loop's counter, boxed in its
		// header, whose register a keep cell's address took before a
		// construction, had Go make the frame with that address for the
		// counter when the constructor threw, and the loop ran on.
		for _, sv := range saves {
			if sv.id == x.ID && !sv.float && sv.frame == 0 {
				return abi.ExitLoc{Kind: abi.ExitSpill, N: int32(sv.slot)}, true
			}
		}
	}
	l, ok := c.exitValue(x)
	if !ok {
		return l, false
	}
	switch l.Kind {
	case abi.ExitConst:
		l.N = c.exitWord(c.exitConstWord(x))
		return l, true
	case abi.ExitSpill, abi.ExitF64Spill, abi.ExitBoolSpill, abi.ExitI32Spill:
		return l, true
	case abi.ExitSlotWord:
		// A home, which nothing writes while the call runs.
		return l, true
	}
	float, kind := l.Kind == abi.ExitF64Reg, abi.ExitSpill
	switch l.Kind {
	case abi.ExitF64Reg:
		kind = abi.ExitF64Spill
	case abi.ExitBoolReg:
		kind = abi.ExitBoolSpill
	case abi.ExitI32Reg:
		kind = abi.ExitI32Spill
	}
	// The value whose register exitValue found: x, or the operand a box is
	// made of.
	in := x
	if remat(x) {
		in = x.Args[0]
		if y := i32Boxed(x); y != nil {
			in = y
		}
	}
	for _, sv := range saves {
		if sv.id == in.ID && sv.reg == int(l.N) && sv.float == float {
			if sv.frame == 0 {
				return abi.ExitLoc{Kind: kind, N: int32(sv.slot)}, true
			}
			if o := sv.frame - 1; (l.Kind == abi.ExitReg || l.Kind == abi.ExitF64Reg) && c.stableSlot(o) && c.slotIsValue(o) {
				return abi.ExitLoc{Kind: abi.ExitSlotWord, N: int32(o)}, true
			}
		}
	}
	return l, false
}

// callBig is where a call's description finds x, an unboxed BigInt of a
// value of its state, after the call: its spill slot, or the one the call
// saves its register in.
func (c *core) callBig(x *ssa.Value, saves []saved) (abi.ExitLoc, bool) {
	l, ok := c.exitBig(x)
	if !ok || l.Kind == abi.ExitI64Spill || l.Kind == abi.ExitU64Spill {
		return l, ok
	}
	for _, sv := range saves {
		if sv.id == x.ID && sv.reg == int(l.N) && !sv.float && sv.frame == 0 {
			l.N = int32(sv.slot)
			if l.Kind == abi.ExitU64Reg {
				l.Kind = abi.ExitU64Spill
			} else {
				l.Kind = abi.ExitI64Spill
			}
			return l, true
		}
	}
	return l, false
}

// stableSlot reports whether nothing writes slot o while a native call
// runs: an operand's, the receiver, or a local no closure assigns -- the
// frame's slots are written only at its exits.
func (c *core) stableSlot(o int) bool {
	return o >= c.f.Locals || o == c.f.ThisSlot || o >= 0 && o < c.f.FrameLocals && !c.f.Assigned(o)
}

// finishExits gives the code's descriptions' frame (abi.ExitFrame) arrays
// of their own, as long as what they hold: grown by doubling, they could
// hold twice that, for as long as the code lives. So too the lists of its
// calls' states and cells, built in the workspace's buffers.
func (c *core) finishExits() {
	c.finishCalls()
	if w := c.ws; w != nil {
		// The code's own copies, which no buffer of the workspace's
		// reaches: the buffers go back to it for the next compile,
		// which writes over them, cleared of the states, which the
		// code keeps alive and the workspace must not.
		goCalls, calls, cells := exact(c.goCalls), exact(c.calls), exact(c.cells)
		clear(c.goCalls)
		clear(c.calls)
		w.goCallsBuf = c.goCalls[:0]
		w.callsBuf = c.calls[:0]
		w.cellsBuf = c.cells[:0]
		c.goCalls, c.calls, c.cells = goCalls, calls, cells
	}
	if f := c.exitFrame; f != nil {
		if w := c.ws; w != nil {
			// Its buffers, for the next compile.
			w.exitSlotsBuf, w.exitTreeBuf, w.exitWordsBuf = f.Slots[:0], f.Tree[:0], f.Words[:0]
			w.exitKidsBuf = c.exitKids[:0]
			w.exitHeadBuf, w.exitNextBuf = c.exitHead[:0], c.exitNext[:0]
			w.exitInlHeadBuf, w.exitInlRunsBuf = c.exitInlHead[:0], c.exitInlRuns[:0]
			w.exitInlinesBuf = f.Inlines[:0]
		}
		if sh := c.callShare; sh != nil {
			sh.recBuf, sh.callTreeBuf = f.CallRecs[:0], f.CallTree[:0]
		}
		// The code's own copies, which no buffer of the workspace's
		// reaches.
		f.Slots, f.Tree, f.Words, f.Inlines = exact(f.Slots), exact(f.Tree), exact(f.Words), exact(f.Inlines)
		f.CallRecs, f.CallTree = exact(f.CallRecs), exact(f.CallTree)
		f.RegHomes, _ = c.keptHomes()
	}
}

// keptExits is the code's exits' descriptions, exits: a copy of their
// length where they were listed in the workspace (inWorkspace), which the
// next compile lists its own in.
func keptExits(exits []*abi.ExitDescriptor, inWorkspace bool) []*abi.ExitDescriptor {
	if inWorkspace {
		return exact(exits)
	}
	return exits
}

// exact is s in an array of its length, or nil for none.
func exact[T any](s []T) []T {
	if len(s) == 0 {
		return nil
	}
	return slices.Clone(s)
}

func (c *core) exitValAt(x *ssa.Value, reg, spill uint8) (abi.ExitLoc, bool) {
	l, ok := c.loc(x)
	switch {
	case !ok || c.isLazy(x):
		return abi.ExitLoc{}, false
	case l.reg >= 0:
		return abi.ExitLoc{Kind: reg, N: int32(l.reg)}, true
	}
	return abi.ExitLoc{Kind: spill, N: int32(l.spill)}, true
}

// exitValue is where an exit finds a tagged value's word: its register or
// spill slot, or what it is made from (materialize).
func (c *core) exitValue(v *ssa.Value) (abi.ExitLoc, bool) {
	switch v.Op {
	case ssa.OpLoadCell:
		if c.isLazy(v) && c.useFlags[v.Args[0].ID]&methodWord != 0 {
			return abi.ExitLoc{Kind: abi.ExitConst}, true
		}
	case ssa.OpConst:
		// Its word is the description's (exitDescriptor).
		return abi.ExitLoc{Kind: abi.ExitConst}, true
	case ssa.OpBoxObject:
		return c.exitValAt(v.Args[0], abi.ExitObjectReg, abi.ExitObjectSpill)
	case ssa.OpBoxF64:
		if x := i32Boxed(v); x != nil {
			// The number of an int32: from the int32, where a loop
			// header's state names it before its conversion is made, or
			// where it is never made (findLazy).
			return c.exitValAt(x, abi.ExitI32Reg, abi.ExitI32Spill)
		}
		return c.exitValAt(v.Args[0], abi.ExitF64Reg, abi.ExitF64Spill)
	case ssa.OpBoxBool:
		return c.exitValAt(v.Args[0], abi.ExitBoolReg, abi.ExitBoolSpill)
	}
	if isFloat(v) {
		return abi.ExitLoc{}, false
	}
	if v.Op == ssa.OpLoadSlot && c.isLazy(v) {
		if _, homed := c.regHome(v.Aux); homed {
			// A register's own load the code leaves in its home
			// (findLazy), which the window Go writes does not hold.
			return abi.ExitLoc{Kind: abi.ExitSlotWord, N: int32(v.Aux)}, true
		}
	}
	return c.exitValAt(v, abi.ExitReg, abi.ExitSpill)
}

// stateOperands are the locations needed to make a lazy state value.
// A keep at a fixed frame offset has no address to keep in a register.
// colorKeeps holds that slot over the guarded pointer's interval.
func stateOperands(v *ssa.Value) []*ssa.Value {
	if v.Op == ssa.OpLoadCell {
		// A lazy load in a state is a method the code holds.
		return nil
	}
	if v.Op == ssa.OpBoxObject && isKeepCell(v.Shadow) {
		return v.Args[1:]
	}
	return v.Args
}

// exitConstWord supplies a lazy constant's tag in a frame or a call.
func (c *core) exitConstWord(v *ssa.Value) uint64 {
	if v.Op == ssa.OpLoadCell {
		return c.enc.TagObject | uint64(v.Args[0].Holders().Method)
	}
	if v.Op == ssa.OpBoxObject {
		return c.enc.TagObject
	}
	return c.constWord(v.Const)
}

// bigKept is the unboxed BigInt v, a tagged value, is the box of (ssa's
// OpBigBox, kept in its cell), or nil.
// exitSlot is a slot an exit writes and its value.
type exitSlot struct {
	slot int
	v    *ssa.Value
}

// exitWrites marks, by slot, the slots an exit of state s writes: every
// one but a value's own slot unchanged and a captured binding's.
func (c *core) exitWrites(s *ssa.FrameState, captured func(int) bool) []bool {
	n := 0
	for i := range s.All() {
		n = max(n, i+1)
	}
	w := make([]bool, n)
	for i, v := range s.All() {
		w[i] = !(v.Op == ssa.OpLoadSlot && v.Aux == i || captured(i) || c.noSlot(i))
	}
	return w
}

// exitDeferred reports whether an exit that goes on natively writes v,
// the value of slot i, once its records are applied (exitThen's
// deferred): no BigInt's box, and nothing that makes its word reads a slot
// the exit writes (written) other than i itself -- its origin is i or a
// slot the exit leaves as it is, its word in a register, a spill slot, a
// constant or made of those. So the exit reads every value before it writes
// any slot a value is read from, as the translation into the records would.
func (c *core) exitDeferred(v *ssa.Value, i int, written []bool) bool {
	if bigKept(v) != nil {
		return false
	}
	if v.Shadow == nil {
		if o, ok := c.origin.Of(v); ok && o >= 0 && o != i && o < len(written) && written[o] {
			return false
		}
	}
	return c.readsOnly(v, written, 4)
}

// readsOnly reports whether making v's word reads no slot of the frame
// that written marks: a slot's load made where it is used (lazy) of a slot
// the exit leaves as it is, or operands that read none, to depth levels; a
// value with a location of its own reads that.
func (c *core) readsOnly(v *ssa.Value, written []bool, depth int) bool {
	if l, ok := c.loc(v); ok && !c.isLazy(v) && (l.reg >= 0 || l.spill >= 0) {
		return true
	}
	switch v.Op {
	case ssa.OpConst, ssa.OpConstI32, ssa.OpConstSource:
		return true
	case ssa.OpLoadSlot:
		return v.Aux >= 0 && v.Aux < len(written) && !written[v.Aux]
	}
	if depth == 0 {
		return false
	}
	for _, a := range v.Args {
		if !c.readsOnly(a, written, depth-1) {
			return false
		}
	}
	return true
}

func bigKept(v *ssa.Value) *ssa.Value {
	if v.Op == ssa.OpKept && v.Args[1].Op == ssa.OpBigBox {
		return v.Args[1].Args[0]
	}
	return nil
}

// exitBig is where an exit finds x, an unboxed BigInt, its value's words
// made of it (abi.ExitLoc's IsBig).
func (c *core) exitBig(x *ssa.Value) (abi.ExitLoc, bool) {
	l, ok := c.loc(x)
	if !ok || c.isLazy(x) {
		return abi.ExitLoc{}, false
	}
	reg, spill := abi.ExitI64Reg, abi.ExitI64Spill
	if x.Type == ssa.Uint64 {
		reg, spill = abi.ExitU64Reg, abi.ExitU64Spill
	}
	if l.reg >= 0 {
		return abi.ExitLoc{Kind: reg, N: int32(l.reg)}, true
	}
	return abi.ExitLoc{Kind: spill, N: int32(l.spill)}, true
}

// goOpWord is what a call of Go stores as its operation (abi.Context's
// GoOp): a call's with its arguments' count and kind, which Go would
// otherwise read from the bytecode.
func goCallWord(site *ssa.CallSite) uint64 {
	if site.Super {
		// A super()'s, of the this slot and the arguments (GoCallSuper).
		return goOpWord(&ssa.CallSite{Go: ssa.GoCall, Argc: site.Argc, Super: true})
	}
	if site.Accessor != ssa.AccessorNone {
		return goOpWord(&ssa.CallSite{Go: ssa.GoCall, Argc: site.Argc, Accessor: site.Accessor, Key: site.NameKey()})
	}
	if site.Spread {
		// call_spread's, of f, the receiver and the array, run whole.
		return goOpWord(&ssa.CallSite{Go: ssa.GoCall, Argc: 3, Whole: true})
	}
	if site.Forward {
		// apply_arguments' (GoCallForward), of f, apply and the receiver.
		return goOpWord(&ssa.CallSite{Go: ssa.GoCall, Argc: site.Argc, Forward: true})
	}
	return goOpWord(&ssa.CallSite{Go: ssa.GoCall, Argc: site.Argc, Method: site.Method, New: site.Pool != 0})
}

// forwardThis is which operand of a call of site, a forwarding one or one
// through Function.prototype.call, is its callee's receiver: x of
// f.apply(x, arguments) and G.call(x, ...), past the function read off f or
// G; or the receiver of a call that spreads an array (ssa.CallSite's
// Spread), f's next.
func forwardThis(site *ssa.CallSite) int {
	if site.Spread {
		return 1
	}
	return 2
}

// Where in the context, among the operands of a call of Go, the call that
// spreads an array (ssa.CallSite's Spread) keeps the array, and its
// elements' address and count, from its checks to its callee's window.
const (
	spreadArray = int32(unsafe.Offsetof(abi.Context{}.GoArgs) + 2*unsafe.Sizeof(abi.GoArg{}))
	spreadFrom  = int32(unsafe.Offsetof(abi.Context{}.GoArgs) + 3*unsafe.Sizeof(abi.GoArg{}))
	spreadCount = spreadFrom + 8
	// The elements of an array with holes, copied with undefined for each
	// (spreadHoles): where the copy ends among the source's, and the copy, a
	// word an element, for abi.MaxGoArgs of which there is room.
	spreadEnd  = spreadFrom + int32(unsafe.Sizeof(abi.GoArg{}))
	spreadHeld = spreadEnd + int32(unsafe.Sizeof(abi.GoArg{}))
)

// The copy has the room it is said to.
const _ = uint(abi.MaxGoArgs-5)*uint(unsafe.Sizeof(abi.GoArg{})) - abi.MaxGoArgs*8

// jitInOp reports whether op, a call of Go's word (goOpWord), is a call of
// a function, a plain one or a method's, whose operands the context holds
// with room for a receiver: one the VM's JITIn and JITInFast may make by
// the handlers (abi.Encoding's). One whose operands are in the callee's
// window (abi.GoOpWindow) is not.
func jitInOp(op uint64) bool {
	kind := op >> abi.GoOpKindShift & 0xff
	return ssa.GoOp(op&0xff) == ssa.GoCall && (kind == 0 || kind == abi.GoCallMethod) && op&abi.GoOpWindow == 0 &&
		int(op>>abi.GoOpArgcShift&0xff)+2 <= abi.MaxGoArgs
}

// linkInSite reports whether register code's native call of site, where
// its callee has no call entry, may go to the VM's linkIn (abi.Encoding's
// LinkInRoutine, mir's linkTo): a call of a function, plain or a method's, of an
// encoding that has the routine -- no construction, super(), getter or
// setter, forwarding call or call through Function.prototype.call, whose
// callee's frame is made otherwise.
func linkInSite(site *ssa.CallSite, enc abi.Encoding) bool {
	if enc.LinkInRoutine == 0 || site.Window == 0 || site.Via != 0 || site.Forward || site.Super || site.Accessor != ssa.AccessorNone ||
		site.Pool != 0 || site.Derived || site.Push || site.Pop || site.Alloc || site.Receiver || site.Literal || site.Argc > 0xff {
		return false
	}
	kind := goCallWord(site) >> abi.GoOpKindShift & 0xff
	return kind == 0 || kind == abi.GoCallMethod
}

// windowGoCall reports whether a call of Go, v, made where register code's
// native call of a function does not make it natively (ssa.CallSite's
// Window), has more operands than the context's (abi.MaxGoArgs): it
// writes them to the callee's window past the VM's stack's top -- the
// function in its register 0, a method call's receiver in 1, the
// arguments from 2 -- where Go reads them (the VM's jitRegGoCallOn),
// as the window's layout is the frame Go makes for the call, its word
// saying so (abi.GoOpWindow, goCallWindow). Register code, whose window
// holds the operands, makes such a call as it makes any other. A call of
// Go of a built-in its site learned (ssa.CallSite's GoWindow) writes them
// there too, at any count (goWindowSite).

func windowGoCall(v *ssa.Value, site *ssa.CallSite) bool {
	return len(v.Args) > abi.MaxGoArgs && site.Window != 0 && !site.Super && !site.Forward && site.Accessor == ssa.AccessorNone
}

// goBuiltinOf is the built-in builtin a call of Go of the built-in its
// site learned (ssa.CallSite's Builtin, goWindowSite) compares its
// function with, for its description st, which names it (Leaf): where Go
// may make the call by the encoding's routine that asks nothing of the
// site (abi.GoStubBuiltin) -- from the level's own code, not an inlined
// callee's, setting the frame's pc, with a keep cell, through
// goCallingLive's routines; 0 otherwise, the call going GoStubCall's way.
func goBuiltinOf(st *abi.GoCallState, saving bool, builtin uintptr, enc abi.Encoding) uintptr {
	if builtin == 0 || saving || enc.GoStubs[abi.GoStubBuiltin] == 0 || enc.CallGo == 0 || st.Inline != 0 || !st.SetsPC || st.Keep == abi.NoKeep || len(st.Args) != 0 {
		return 0
	}
	st.Leaf = builtin
	return builtin
}

// goWindowSite reports whether v, a call of Go (ssa.CallSite's Go), is a
// built-in's call its site learned (ssa.CallSite's GoWindow), a plain or
// a method call of its function's operands: it writes them to the
// callee's window past the VM's stack's top, as windowGoCall's call
// does, where Go calls the built-in on them in place (the VM's
// jitRegBuiltinMade), as V8's code calls a C++ builtin on its arguments
// on the stack -- not to the context's GoArgs, which Go would copy there.
func goWindowSite(v *ssa.Value, site *ssa.CallSite) bool {
	return site.GoWindow && site.Go == ssa.GoCall && !site.New && !site.Super && !site.Forward && site.Accessor == ssa.AccessorNone &&
		site.Via == 0 && site.Pool == 0 && site.Give == 0 && site.GenMake == 0 && len(site.Gens) == 0 && !site.Unfed &&
		len(v.Args) == site.Argc+1+b2i(site.Method)
}

// windowGoDisp is where in the callee's window a wide call of Go
// (windowGoCall) writes its operand i: a method call's receiver, its first
// operand, in register 1, the function in 0, the arguments from 2.
func windowGoDisp(i int, method bool, vs int32) int32 {
	switch {
	case method && i == 0:
		return vs
	case method && i == 1:
		return 0
	case method:
		return int32(i) * vs
	case i == 0:
		return 0
	}
	return int32(i+1) * vs
}

// anyByCode reports whether one of sites, a call's, checks its function by
// its code (ssa.CallSite's ByCode), which looks into it.
func anyByCode(sites []*ssa.CallSite) bool {
	return slices.ContainsFunc(sites, func(t *ssa.CallSite) bool { return t.ByCode != 0 })
}

// anyBase reports whether one of sites, a super()'s, is a base constructor,
// native code's to give an object to: made ahead, for the frame.
func anyBase(sites []*ssa.CallSite) bool {
	return slices.ContainsFunc(sites, func(t *ssa.CallSite) bool { return !t.Derived })
}

// givesReceiver reports whether a call of sites may call a base
// constructor, whose result, if not an object, is its receiver: a
// construction or a super() of one of them, whichever, a derived
// constructor's result being its own. The call's first function alone does
// not say: a construction that has met a derived class and then a base one
// constructs with either.
func givesReceiver(sites []*ssa.CallSite) bool {
	for _, t := range sites {
		if (t.Pool != 0 || t.Super) && !t.Derived {
			return true
		}
	}
	return false
}

// derivedFunction is the function object whose code a derived
// construction runs (abi.Context's Function): the class constructed, or,
// for one with no constructor of its own, the class whose code it runs
// (ssa.CallSite's Parent).
func derivedFunction(t *ssa.CallSite) uintptr {
	if t.Parent != 0 {
		return t.Parent
	}
	return t.Callee
}

// leafFast reports whether a call of Go, site, is a leaf's that native
// code makes through the VM's routine for them (abi.Encoding's LeafFast):
// one that knows its leaf (ssa.CallSite's Leaf), of an encoding that has
// the routine.
func leafFast(site *ssa.CallSite, enc abi.Encoding) bool {
	return site.Go == ssa.GoLeaf && site.Leaf != 0 && enc.LeafFast != 0
}

// mathStub is where native code jumps for op, a Math function Go computes
// (ssa.GoPow, GoMod, GoMath, GoAtan2, GoHypot), through its own routine
// (abi.Encoding's GoStubs): its operands and result in the floating-point
// registers abi.GoStub says, no description, never refused. 0 sends it the
// general way: an encoding without the routine, or code that calls no Go.
func (c *core) mathStub(op ssa.GoOp) uint64 {
	if c.enc.CallGo == 0 {
		return 0
	}
	switch op {
	case ssa.GoPow:
		return c.enc.GoStubs[abi.GoStubPow]
	case ssa.GoMod:
		return c.enc.GoStubs[abi.GoStubMod]
	case ssa.GoMath:
		return c.enc.GoStubs[abi.GoStubMath]
	case ssa.GoAtan2:
		return c.enc.GoStubs[abi.GoStubAtan2]
	case ssa.GoHypot:
		return c.enc.GoStubs[abi.GoStubHypot]
	}
	return 0
}

// goStub is where native code jumps for the call of Go st describes
// through the operation's own routine (abi.Encoding's GoStubs), its
// operands in the context's GoArgs, where the call writes them -- not
// GoFast, whose Go reads the description and dispatches on every kind of
// call -- or 0 for the general way: an operation with no routine, an
// encoding without it, code that calls no Go, a description of operands
// (the routine reads none), a keep cell past the context's.
func (c *core) goStub(st *abi.GoCallState) uint64 {
	if c.enc.CallGo == 0 || len(st.Args) != 0 || st.Keep == abi.NoKeep {
		return 0
	}
	switch ssa.GoOp(st.Op & 0xff) {
	case ssa.GoAppend:
		return c.enc.GoStubs[abi.GoStubAppend]
	case ssa.GoAdd:
		return c.enc.GoStubs[abi.GoStubAdd]
	case ssa.GoConcat:
		return c.enc.GoStubs[abi.GoStubConcat]
	case ssa.GoDelete, ssa.GoDeleteStrict:
		return c.enc.GoStubs[abi.GoStubDelete]
	case ssa.GoIndexOf:
		return c.enc.GoStubs[abi.GoStubIndexOf]
	case ssa.GoIndex:
		return c.enc.GoStubs[abi.GoStubIndex]
	case ssa.GoKeyedWrite:
		return c.enc.GoStubs[abi.GoStubKeyedWrite]
	case ssa.GoHas:
		return c.enc.GoStubs[abi.GoStubHas]
	case ssa.GoCall:
		// Of the kinds Go makes without a frame where it can, by its kind,
		// which the code knows.
		switch st.Op >> abi.GoOpKindShift & 0xff {
		case abi.GoCallSet:
			return c.enc.GoStubs[abi.GoStubSet]
		case abi.GoCallForOf:
			return c.enc.GoStubs[abi.GoStubForOf]
		case abi.GoCallRest:
			return c.enc.GoStubs[abi.GoStubRest]
		case abi.GoCallStep:
			return c.enc.GoStubs[abi.GoStubStep]
		case abi.GoCallForIn:
			return c.enc.GoStubs[abi.GoStubForIn]
		case abi.GoCallCompare, abi.GoCallOperate:
			return c.enc.GoStubs[abi.GoStubCompare]
		case 0, abi.GoCallMethod:
			// A call of a function: its routine makes a built-in's call at
			// the run's own level, on the callee's window in place where
			// the call wrote its operands there (abi.GoOpWindow), and goes
			// the way GoFast goes otherwise.
			if jitInOp(st.Op) || st.Op&abi.GoOpWindow != 0 {
				return c.enc.GoStubs[abi.GoStubCall]
			}
		}
	}
	return 0
}

// goLiveDirect and goLiveMap say how goCallingLive makes a call of Go:
// straight to a routine of the VM's, which leaves the frame's registers for
// the site to read again, and with its map (abi.Context's FrameMap) set and
// cleared by the site.
const (
	goLiveDirect uint8 = 1 << iota
	goLiveMap
)

// goLiveFlags is goLiveDirect and goLiveMap of the call of Go st describes,
// to target where direct. The routine a call goes through sets its map and
// clears it -- the VM's, or the code's own (liveCall, savingCall) -- so that
// a site need not, but where the handlers may make the call and come back to
// the site themselves (JITInFast, the routine of comparisons).
func (c *core) goLiveFlags(st *abi.GoCallState, target uint64, direct bool) uint8 {
	switch {
	case !direct:
		return 0
	case c.enc.JITInFast != 0 && jitInOp(st.Op), target == c.enc.GoStubs[abi.GoStubCompare]:
		return goLiveDirect | goLiveMap
	}
	return goLiveDirect
}

// lengthWrites reports whether a call of Go, site, of argc operands, is a
// property's write of length (abi.Encoding's LengthKey), which native code
// makes itself where it shortens an array (lengthWrite), the call Go's
// otherwise: the receiver and the value, the values 8 bytes.
func lengthWrites(site *ssa.CallSite, argc int, enc abi.Encoding) bool {
	return site.Go == ssa.GoCall && site.Accessor == ssa.AccessorSet && enc.LengthKey != 0 && site.NameKey() == enc.LengthKey &&
		argc == 2 && enc.ValueSize == 8
}

// numberParts is which operand, k, of a call of Go, site, of argc
// operands, native code converts to a string where it is an int32
// (CallSite's Numbers) with the routine the code's sites share
// (numberStringCall), and whether its string is the call's result
// (replace) -- an addition of the empty string, String(x) and
// x.toString(), a template of one part -- or is given to Go in its place:
// an append to a string. ok is false for none: a BigInt's site, or an
// encoding that does not say where the runtime keeps its numbers'
// strings.
func numberParts(site *ssa.CallSite, argc int, enc abi.Encoding) (k int, replace, ok bool) {
	if site.Numbers == 0 || site.Big || argc > abi.MaxGoArgs || enc.ValueSize != 8 || enc.CallGo == 0 ||
		enc.HostIntStrings == 0 || enc.HostNumberStrings == 0 || enc.HostNumberPool == 0 || enc.NumberBlockBytes == 0 {
		return 0, false, false
	}
	parts := site.Numbers & uint16(1<<argc-1)
	if bits.OnesCount16(parts) != 1 {
		return 0, false, false
	}
	k = bits.TrailingZeros16(parts)
	switch site.Go {
	case ssa.GoLeaf:
		replace = true
	case ssa.GoAdd:
		if argc != 2 || site.Owned && site.Prefix {
			return 0, false, false
		}
		replace = !site.Owned
	case ssa.GoAppend:
		if argc != 2 {
			return 0, false, false
		}
	case ssa.GoConcat:
		if argc != 1 {
			return 0, false, false
		}
		replace = true
	default:
		return 0, false, false
	}
	if !replace && k != 1 {
		return 0, false, false
	}
	return k, replace, true
}

// numbersAdd reports whether a call of Go, site, of operands args, is an
// addition native code makes itself of two numbers (addNumbers), before
// anything else is asked where nothing asks an operand's kind (addCall): a
// sum or an append whose site met a string, neither of its operands a
// string's constant. A BigInt's site is Go's.
func numbersAdd(site *ssa.CallSite, args []*ssa.Value, enc abi.Encoding) bool {
	if site.Go != ssa.GoAdd && site.Go != ssa.GoAppend || site.Big || len(args) != 2 || enc.ValueSize != 8 || enc.WriteBarrier == 0 || enc.CallGo == 0 {
		return false
	}
	for _, x := range args {
		if _, ok := constString(x); ok || x.Op == ssa.OpConst && x.Const.Kind != ir.Number {
			return false
		}
	}
	return true
}

// stringAdds reports whether a call of Go, site, of argc operands, is an
// addition native code makes where its sum is a short string, of two
// strings or of a string and an int32 (CallSite's Numbers, both operands;
// stringAddCall): where the encoding says where the runtime keeps its
// blank strings.
func stringAdds(site *ssa.CallSite, argc int, enc abi.Encoding) bool {
	return site.Go == ssa.GoAdd && !site.Owned && !site.Big && argc == 2 && site.Numbers == 3 && enc.ValueSize == 8 &&
		enc.CallGo != 0 && enc.HostNumberPool != 0 && enc.NumberBlockBytes != 0 && enc.StringHdrSize != 0
}

// constString is the string of x where x is a string's constant: its word
// (ssa's embedStrings), or a load of its cell (ssa.Value's ConstString).
func constString(x *ssa.Value) (string, bool) {
	if x.Op == ssa.OpConst && x.IC != nil && x.IC.HasStr {
		return x.IC.Str, true
	}
	if x.Op != ssa.OpLoadCell || len(x.Args) != 1 {
		return "", false
	}
	return x.Args[0].ConstString()
}

// asciiString reports whether every byte of s is below 0x80: a code unit
// each.
func asciiString(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// numberTo's answers (numberStringCall): the string made, the value left
// to Go, the runtime's pool of strings run out.
const (
	numberGo     = 1
	numberRefill = 2
)

// frameSlot is a NumberSlots half (numberSlots) naming the frame's slot at
// disp from the operands' register, a keep cell's (keepDisp). When tagged is
// true (the function also has a context-output number conversion), its top bit
// distinguishes it from a word of the context.
func frameSlot(disp int32, tagged bool) int32 {
	if tagged {
		return int32(uint32(disp) | 1<<31)
	}
	return disp
}

// numberSlots is the word numberTo passes the routine (abi.Context's
// NumberSlots): the offsets of the value converted and of where its string
// goes, each the context's or the frame's (frameSlot).
func numberSlots(in, out int32) uint64 {
	return numberConst(uint64(uint32(in)) | uint64(uint32(out))<<32)
}

// numberConst is w, a constant that is a number whatever its size (NumberWord).
func numberConst(w uint64) uint64 {
	if NumberWord != nil {
		NumberWord(w)
	}
	return w
}

// NumberWord, where a test sets it, is told each constant of a code that is
// a number but may be an address by its size (numberConst): two offsets
// packed in a word, an operation's word, a loop's mark, the bits of a BigInt
// or of a set of names, a divisor's reciprocal, a double, which one below
// 2^-1022 may be, eight bytes of a string, where the last are zeros. A test
// that looks for the addresses code has (package vm's of what the code holds)
// takes every other constant of such a size for one, so that a new kind of
// such a number fails it until it is told here. Codes are compiled in several
// goroutines at once, which all call it.
var NumberWord func(w uint64)

// goOpWord is the word a call of Go, site, passes Go (abi.Context's GoOp).
// forInStarts reports whether a call of Go of argc operands, of site, is a
// for...in's start native code makes where it can (forInStart): where the
// encoding says where the VM keeps a layout's keys, the realm's chains and
// the runtime's last cursor.
func forInStarts(site *ssa.CallSite, argc int, enc abi.Encoding) bool {
	return site.ForIn && argc == 1 && enc.ValueSize == 8 && enc.WriteBarrier != 0 && enc.IterState != 0 && enc.ForInState != 0 &&
		enc.HostForInLast != 0 && enc.SideForIn != 0
}

// forInCursor reports whether x is the cursor a for...in's start in the same
// code made (forInStarts), which is nearly always the runtime's last, at
// HostForInLast: a step and the loop's end find its state there, where the
// cursor's object is reached by its number, its header, its record outside
// the heap and that one's payload, each load waiting for the one before.
func forInCursor(x *ssa.Value, enc abi.Encoding) bool {
	if x.Op == ssa.OpKept {
		x = x.Args[1] // the call, whose cell the kept value is
	}
	calls := x.Calls()
	return len(calls) == 1 && forInStarts(calls[0], len(x.Args), enc)
}

// restMakes reports whether a call of Go of argc operands, of site, is an
// object pattern's rest native code makes where it can (restMake): where
// the encoding says where the VM keeps a layout's, of a source and no more
// keys than one keeps.
func restMakes(site *ssa.CallSite, argc int, enc abi.Encoding) bool {
	return site.ObjectRest != 0 && argc >= 1 && argc <= 1+abi.RestMaxKeys && enc.ValueSize == 8 && enc.ShapeSide != 0
}

func goOpWord(site *ssa.CallSite) uint64 {
	op := uint64(site.Go)
	if site.Go == ssa.GoArith || site.Go == ssa.GoAdd || site.Go == ssa.GoAppend {
		// What of its operands' BigInts it may give back.
		op |= uint64(site.Release) << abi.GoOpKindShift
	}
	if site.Owned {
		op |= abi.GoOpOwned
		if site.Prefix {
			op |= abi.GoOpPrefix
		}
	}
	if site.Go == ssa.GoClosure || site.Go == ssa.GoClose || site.Go == ssa.GoCompare || site.Go == ssa.GoNewArray || site.Go == ssa.GoIndexOf || site.Go == ssa.GoArith ||
		site.Go == ssa.GoBigString || site.Go == ssa.GoHas {
		// The template's constant, the first local closed, the operator
		// compared with or applied, whether an array has room, an
		// indexOf's form, a toString's arguments, or whether the key is a
		// private name's (abi.GoOpIndexShift).
		op |= uint64(uint32(site.Argc)) << abi.GoOpIndexShift
	}
	if site.Go == ssa.GoKeyedWrite {
		// The atom of the key the code knows it to be, or 0.
		op |= uint64(site.NameKey()) << abi.GoOpIndexShift
	}
	if (site.Go == ssa.GoClosure || site.Go == ssa.GoCells || site.Go == ssa.GoClose) && site.Pool != 0 {
		op |= abi.GoClosurePool << abi.GoOpKindShift
	}
	if site.Go == ssa.GoConcat || site.Go == ssa.GoArgument || site.Go == ssa.GoHost {
		// Its operands' count; an argument's read or the arguments' count.
		op |= uint64(site.Argc) << abi.GoOpArgcShift
	}
	if site.Go == ssa.GoLeaf {
		// Its arguments, and whether a receiver comes before them.
		op |= uint64(site.Argc) << abi.GoOpArgcShift
		if site.Method {
			op |= abi.GoCallMethod << abi.GoOpKindShift
		}
		// Which of String.prototype's slice, substring and substr
		// GoStubSubstring's routine makes.
		switch site.LeafKind {
		case ssa.LeafSlice:
			op |= abi.SubstringSlice << abi.GoOpIndexShift
		case ssa.LeafSubstring:
			op |= abi.SubstringSubstring << abi.GoOpIndexShift
		case ssa.LeafSubstr:
			op |= abi.SubstringSubstr << abi.GoOpIndexShift
		}
	}
	if site.Go == ssa.GoCall {
		op |= uint64(site.Argc) << abi.GoOpArgcShift
		switch {
		case site.Method:
			op |= abi.GoCallMethod << abi.GoOpKindShift
		case site.New:
			op |= abi.GoCallNew << abi.GoOpKindShift
		case site.ForOf:
			op |= abi.GoCallForOf << abi.GoOpKindShift
		case site.ForIn:
			op |= abi.GoCallForIn << abi.GoOpKindShift
		case site.Rest:
			op |= abi.GoCallRest << abi.GoOpKindShift
		case site.StepResult:
			// A loop's step's, or a destructuring's (Fill).
			op |= abi.GoCallStepResult << abi.GoOpKindShift
		case site.Fill:
			op |= abi.GoCallFill << abi.GoOpKindShift
		case site.Step:
			op |= abi.GoCallStep << abi.GoOpKindShift
		case site.Iter != 0:
			op |= abi.GoCallIter<<abi.GoOpKindShift | uint64(site.Iter)<<abi.GoOpIndexShift
		case site.TypeOf:
			op |= abi.GoCallTypeOf << abi.GoOpKindShift
		case site.InstanceOf:
			op |= abi.GoCallInstanceOf << abi.GoOpKindShift
		case site.Super:
			op |= abi.GoCallSuper << abi.GoOpKindShift
		case site.Forward:
			op |= abi.GoCallForward << abi.GoOpKindShift
		case site.Compare:
			// A branch's comparison, its operator in the high half.
			op |= abi.GoCallCompare<<abi.GoOpKindShift | uint64(site.Operator)<<abi.GoOpIndexShift
		case site.Operate:
			// An operator, as a comparison's, and the one of one operand it
			// makes.
			op |= abi.GoCallOperate<<abi.GoOpKindShift | uint64(site.Operator)<<abi.GoOpIndexShift | uint64(site.Form)<<abi.GoOpFormShift
		case site.Whole:
			op |= abi.GoCallWhole << abi.GoOpKindShift
		case site.Instr != 0:
			op |= abi.GoCallOp<<abi.GoOpKindShift | uint64(site.Instr)<<abi.GoOpIndexShift
		case site.Accessor == ssa.AccessorGet:
			op |= abi.GoCallGet<<abi.GoOpKindShift | uint64(site.NameKey())<<abi.GoOpIndexShift
		case site.Accessor == ssa.AccessorSet:
			op |= abi.GoCallSet<<abi.GoOpKindShift | uint64(site.NameKey())<<abi.GoOpIndexShift
		}
	}
	return op
}

// goOperands is what the call of Go op of v is given of v's operands: all
// but a loop's step's cursor's state (ssa's CursorState), native code's own.
// Those of a call an instruction makes whole are as many as its word says
// (abi.GoCallOperands), by which a collection within it finds them: it
// panics, the compile refused, where v has any other number.
func goOperands(v *ssa.Value, op uint64) []*ssa.Value {
	args := v.Args
	if s := v.Calls()[0]; s.Step && len(args) == 2 {
		args = args[:1]
	}
	if ssa.GoOp(op&0xff) == ssa.GoCall && len(args) != abi.GoCallOperands(op) {
		panic(fmt.Sprintf("jit: a call of Go %#x of %d operands, its word says %d", op, len(args), abi.GoCallOperands(op)))
	}
	return args
}

// b2i is 1 for true, 0 for false.
func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// genNexts reports whether v, a method call Go would make, of no argument
// or one, calls a generator's next natively (ssa.CallSite's Gens on a
// call, genNext): of 8-byte values, the encoding knowing a generator's
// layout, an object's properties and the collector's flag, the call its
// result objects' pool.
func genNexts(v *ssa.Value, enc abi.Encoding) bool {
	if enc.GenClosure == 0 || enc.ValueSize != 8 || enc.WriteBarrier == 0 || enc.ObjectProps == 0 || len(v.Calls()) != 1 {
		return false
	}
	site := v.Calls()[0]
	return site.Go == ssa.GoCall && site.Method && !site.Step && len(site.Gens) != 0 && site.GenNext != 0 && site.Pool != 0 &&
		site.Argc <= 1 && len(v.Args) == site.Argc+2
}

// genForOfs reports whether v, a for...of's cursor's making Go would make
// (ssa.CallSite's ForOf), takes a generator's room's cursor natively
// (ssa.CallSite's GenIter, genForOf): of 8-byte values, the encoding
// knowing a generator's room, an object's layout and the collector's flag.
func genForOfs(v *ssa.Value, enc abi.Encoding) bool {
	if enc.GenClosure == 0 || enc.GenRoomCursor == 0 || enc.IterState == 0 || enc.ValueSize != 8 || enc.WriteBarrier == 0 ||
		enc.ObjectProps == 0 || enc.ObjectShape == 0 || len(v.Calls()) != 1 {
		return false
	}
	site := v.Calls()[0]
	return site.Go == ssa.GoCall && site.ForOf && site.GenIter != 0 && site.GenIterFn != 0 && site.GenNext != 0 && len(v.Args) == 1
}

// createMakes reports whether v, a leaf's call (ssa.GoLeaf) of
// Object.create of a receiver and one argument, makes its object natively
// from its pool (ssa.CallSite's Pool, createMake): of 8-byte values, the
// encoding knowing the VM's routine for leaves, which makes any other.
func createMakes(v *ssa.Value, enc abi.Encoding) bool {
	if len(v.Calls()) != 1 || enc.ValueSize != 8 {
		return false
	}
	site := v.Calls()[0]
	return leafFast(site, enc) && site.Pool != 0 && site.Method && site.Argc == 1 && len(v.Args) == 3
}

// genMakes reports whether v, a call Go would make, makes a generator
// natively (ssa.CallSite's GenMake, genMake): of 8-byte values, the
// encoding knowing a generator's layout, an object's properties and the
// collector's flag, the call its generators' pool.
func genMakes(v *ssa.Value, enc abi.Encoding) bool {
	if enc.GenClosure == 0 || enc.ValueSize != 8 || enc.WriteBarrier == 0 || enc.ObjectProps == 0 || enc.ShapeKeys == 0 || len(v.Calls()) != 1 {
		return false
	}
	site := v.Calls()[0]
	ops := site.Argc + 1
	if site.Method {
		ops++
	}
	return site.Go == ssa.GoCall && site.GenMake != 0 && site.Pool != 0 && !site.New && !site.Step && len(v.Args) == ops
}

// genMakeArgs has put write what a generator a call v makes natively
// (genMake) is given: the receiver of a method call, at the generator's
// GenThis, then each argument up to the function's parameters and locals,
// at its place in the generator's values (vals).
func genMakeArgs(v *ssa.Value, enc abi.Encoding, put func(x *ssa.Value, off int32, vals bool)) {
	site := v.Calls()[0]
	at := 0
	if site.Method {
		put(v.Args[0], enc.GenThis, false)
		if site.GenThisAt != 0 {
			// A register generator's register 1 too (CallSite's GenThisAt).
			put(v.Args[0], int32(site.GenThisAt-1)*int32(enc.ValueSize), true)
		}
		at = 1
	}
	for i := 0; i < site.Argc && i < site.Params && site.GenArgAt+i < site.LocalCount; i++ {
		put(v.Args[at+1+i], int32(site.GenArgAt+i)*int32(enc.ValueSize), true)
	}
}

// stepGens reports whether v, a loop's step (ssa.CallSite's Step), resumes
// generators natively (CallSite's Gens): of 8-byte values, the encoding
// knowing a generator's layout and the collector's flag.
func stepGens(v *ssa.Value, enc abi.Encoding) bool {
	if enc.GenClosure == 0 || enc.ValueSize != 8 || enc.WriteBarrier == 0 || len(v.Calls()) != 1 {
		return false
	}
	site := v.Calls()[0]
	return len(site.Gens) != 0 && site.GenNext != 0
}

// framesOperator reports whether v is a call of an operator's or a
// comparison's routine (ssa.CallSite's Operate, Compare) from an inlined
// frame, which describes the frames it is made from as a call of a function
// from one does (abi.CallState's Inlines): the routine calls an operand's
// valueOf, past them, and Go makes them where the callee has it need them.
func framesOperator(v *ssa.Value) bool {
	if v.Op != ssa.OpCall || v.State == nil || v.State.Inline == nil || len(v.Calls()) != 1 {
		return false
	}
	return v.Calls()[0].Operate || v.Calls()[0].Compare
}

// laterUse is a state allocate's uses meet, put off to its block's end:
// where, at whose instruction's own, and whether Go refuses the call it
// is the state of (allocate's laterState).
type laterUse struct {
	s       *ssa.FrameState
	at, own int32
	refused bool
}

// stateAsk is what the states allocate meets in a block ask of a node of
// their slots: the last position, the last that Go does not refuse (-1
// for none), and the first instruction's own (MaxInt32 for none), the
// block's mark.
type stateAsk struct{ mark, end, hot, own int32 }

// leafTarget is where a leaf's call, site, jumps: the routine of its
// built-in's own (abi.GoStubs) where the encoding has one for the
// built-in's kind and the call's arguments -- RegExp.prototype's exec and
// test, String.prototype's match, search, split, replace and replaceAll
// called with a RegExp, Array.prototype.join, String.prototype's slice,
// substring and substr -- or the leaves' routine of Go, LeafFast. A built-in's routine goes on to LeafFast itself for a
// call it does not make.
func (c *core) leafTarget(site *ssa.CallSite) uint64 {
	stub := abi.GoStub(-1)
	switch {
	case !site.Method:
	case site.LeafKind == ssa.LeafArrayJoin:
		stub = abi.GoStubArrayJoin
	case site.LeafKind == ssa.LeafSlice || site.LeafKind == ssa.LeafSubstring || site.LeafKind == ssa.LeafSubstr:
		stub = abi.GoStubSubstring
	case site.Argc == 1:
		switch site.LeafKind {
		case ssa.LeafRegExpExec:
			stub = abi.GoStubRegExpExec
		case ssa.LeafRegExpTest:
			stub = abi.GoStubRegExpTest
		case ssa.LeafRegExpMatch:
			stub = abi.GoStubRegExpMatch
		case ssa.LeafRegExpSplit:
			stub = abi.GoStubRegExpSplit
		case ssa.LeafRegExpSearch:
			stub = abi.GoStubRegExpSearch
		}
	case site.Argc == 2:
		switch site.LeafKind {
		case ssa.LeafRegExpReplace:
			stub = abi.GoStubRegExpReplace
		case ssa.LeafRegExpReplaceAll:
			stub = abi.GoStubRegExpReplaceAll
		case ssa.LeafRegExpSplit:
			stub = abi.GoStubRegExpSplit
		}
	}
	if stub >= 0 && c.enc.GoStubs[stub] != 0 {
		return c.enc.GoStubs[stub]
	}
	return c.enc.LeafFast
}

// u32DivMagic returns an exact 64-bit unsigned multiplier m and right shift
// sh such that (uint64(x)*m)>>sh == x/d for every uint32 x without uint64
// overflow, for a non-power-of-two divisor d >= 3.
func u32DivMagic(d uint32) (m uint64, sh uint8, ok bool) {
	if d < 3 || d&(d-1) == 0 {
		return 0, 0, false
	}
	l := uint8(bits.Len32(d - 1)) // 2 <= l <= 32, 2^(l-1) < d < 2^l
	for _, try := range [2]uint8{31 + l, 32 + l} {
		if try >= 64 {
			continue
		}
		p := uint64(1) << try
		cand := (p + uint64(d) - 1) / uint64(d)
		if hi, _ := bits.Mul64(cand, math.MaxUint32); hi != 0 {
			continue
		}
		rem := cand*uint64(d) - p
		if hi, lo := bits.Mul64(rem, math.MaxUint32); hi == 0 && lo < p {
			return cand, try, true
		}
	}
	return 0, 0, false
}

// heapNoRef reports whether x is guaranteed never to carry an engine-heap Ref
// (so storing x into an object or array needs no StickyImmix write barrier).
func (c *core) heapNoRef(x *ssa.Value) bool {
	if x.Shadow == nil && c.origin.At(x) < 0 {
		return true
	}
	if x.Op == ssa.OpConst && x.Const.Bits>>48 != uint64(c.enc.HeapRefPrefix) {
		return true
	}
	return false
}

// madeRoot is the value that made the object x is, past the checks and the
// copies of it.
func madeRoot(x *ssa.Value) *ssa.Value {
	for {
		switch {
		case x.Op == ssa.OpObjectOf:
			x = x.Args[0]
		case x.Op == ssa.OpKept:
			x = x.Args[1]
		case x.Op == ssa.OpLoadCell && x.Args[0].Op == ssa.OpCallCell:
			x = x.Args[0].Args[0]
		default:
			return x
		}
	}
}

// endTold carries one object across a fallthrough with no other
// entry. Only a back edge can poll, and it goes to a loop header.
// Keep the search in isTold bounded by the work of this block
// and one more object, however long the chain of blocks.
func (c *core) endTold(b, next *ssa.Block) {
	if len(c.told) == 0 {
		return
	}
	if len(c.told) != 1 || b.Kind != ssa.BlockPlain || next == nil || b.Succs[0] != next ||
		next.LoopHeader || next.PC < 0 || len(next.Preds) != 1 {
		c.told = c.told[:0]
	}
}

// isTold reports whether the collector is known to be told, where the value now
// emitted stands, of the object x is: the path here made the object or ran the
// barrier for it, with nothing since in which a collection may begin (told).
// The code of a heap that checks what is done to it asks (checkTold).
func (c *core) isTold(x *ssa.Value) bool {
	return slices.Contains(c.told, madeRoot(x))
}

// noteTold keeps told as it is past v, a value just emitted in its block. An
// object taken from a pool has the bit the barrier asks for, which only a
// collection takes away, as the barrier gives it to any other; one begins where
// script or a poll runs, and so in no value named here, nor while Go fills a pool.
// No object has waited in its pool through a collection, which empties it
// (the VM's jitYoung), but for a regular expression literal's (CallSite's
// Reused), which may be old.
func (c *core) noteTold(v *ssa.Value) {
	switch v.Op {
	case ssa.OpCall:
		if calls := v.Calls(); len(calls) == 1 && calls[0].Go == 0 && (calls[0].Literal && !calls[0].Reused || calls[0].Receiver) {
			// A new object. Go, asked for more of them, runs no script.
			c.told = append(c.told, v)
			return
		}
	case ssa.OpPropWrite:
		if definesOnly(v) && len(v.Adds()) == 0 && v.Type != ssa.Bool {
			// A literal's or a class's field: added here, by Go, or not past here.
			if o := madeRoot(v.Args[0]); !slices.Contains(c.told, o) {
				c.told = append(c.told, o)
			}
			return
		}
	default:
		if quiet(v) {
			return
		}
	}
	c.told = c.told[:0]
}

// quiet reports whether v leaves everything there before it as it was: it
// calls no function and polls nothing, so that no script runs and no collection
// begins, it writes no property and no element, and it changes no array's
// length and no object's layout. It may exit, and a call of Go it makes only
// computes something (ssa.GoOp's KeepsAll), which checkQuiet holds in the
// tests' builds.
func quiet(v *ssa.Value) bool {
	switch v.Op {
	case ssa.OpLoadSlot, ssa.OpConst, ssa.OpConstF64, ssa.OpConstI32, ssa.OpConstCell, ssa.OpUpvalueCell, ssa.OpUnboxF64,
		ssa.OpNumberF64, ssa.OpOddballF64, ssa.OpCheckInit, ssa.OpCheckTrue, ssa.OpTruth, ssa.OpArrayOf, ssa.OpObjectOf,
		ssa.OpTypeIs, ssa.OpSameObject, ssa.OpSameCode, ssa.OpPropRead, ssa.OpPropCell, ssa.OpLoadCell, ssa.OpGlobalCell,
		ssa.OpLexCell, ssa.OpBindingCell, ssa.OpLocalCell, ssa.OpHolderCell, ssa.OpChainCheck, ssa.OpFreeze, ssa.OpBoxF64,
		ssa.OpBoxBool, ssa.OpBoxObject, ssa.OpAddF64, ssa.OpSubF64, ssa.OpMulF64, ssa.OpDivF64, ssa.OpNegF64, ssa.OpCmpF64,
		ssa.OpToInt32, ssa.OpAndI32, ssa.OpOrI32, ssa.OpXorI32, ssa.OpShlI32, ssa.OpSarI32, ssa.OpShrU32, ssa.OpNotI32,
		ssa.OpI32ToF64, ssa.OpU32ToF64, ssa.OpAddI32, ssa.OpSubI32, ssa.OpAddI32Ov, ssa.OpSubI32Ov, ssa.OpMulI32, ssa.OpCmpI32,
		ssa.OpCheckI32,
		ssa.OpKeepRef, ssa.OpKeep, ssa.OpKept, ssa.OpCallCell, ssa.OpElemRead, ssa.OpElemCell, ssa.OpLength,
		ssa.OpKeyIs, ssa.OpEqWord, ssa.OpSameBits, ssa.OpSameSymbol, ssa.OpCellNone, ssa.OpNumberIs, ssa.OpPrimitive,
		ssa.OpStrictNullish, ssa.OpLooseNullish, ssa.OpTruthF64, ssa.OpNot:
		return true
	}
	return false
}

// plainStore reports whether a store of x tells the engine heap's barrier of
// nothing, as x is no reference (heapNoRef). The code of a heap that checks
// what is done to it looks at x where it is stored so (checkPlain).
func (c *core) plainStore(x *ssa.Value) bool { return c.heapNoRef(x) || c.enc.PlainStores }

// followsAddition is for adjacent writes only. Even a lookup or a
// poll that preserves the slots can give a prototype a layout of its
// own. Adding a property must then invalidate its chain through Go.
//
// The second write checks neither the layout nor whether the object can
// be extended, and does not log it: the first did. Where that one found
// no room, Go made it, which checks the same and logs the object as it
// stores the layout, with no safepoint before the second.
func followsAddition(prev, v *ssa.Value) bool {
	if prev.Op != ssa.OpPropWrite || prev.Type == ssa.Bool || prev.Args[0] != v.Args[0] {
		return false
	}
	a, b := prev.Add(), v.Add()
	return a != nil && b != nil && a.Next != 0 && a.Next == b.From && onlyAddition(prev) && onlyAddition(v)
}

// onlyAddition reports whether a write with an addition has neither
// another transition nor a way to find an existing property.
func onlyAddition(v *ssa.Value) bool {
	return len(v.Adds()) == 0 && v.Const.Bits == 0 && len(v.Cases()) == 0 &&
		v.Holders() == nil && !v.Megamorphic() && !v.Scans()
}

// definesOnly reports whether property write v only adds its property, a
// literal's or a class's field, along the transitions it has
// (ssa.PropertyAdd's Define): an object of any other layout is Go's.
func definesOnly(v *ssa.Value) bool {
	a := v.Add()
	if a == nil && len(v.Adds()) != 0 {
		a = v.Adds()[0]
	}
	return a != nil && a.Define && v.Const.Bits == 0 && len(v.Cases()) == 0
}
