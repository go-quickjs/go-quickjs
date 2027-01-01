package opt

import (
	"sync"

	wjit "github.com/go-quickjs/go-quickjs/wasm/internal/jit"
	"github.com/go-quickjs/go-quickjs/wasm/internal/module"
)

// workspace is what a compile works in -- the IR's values and blocks, the
// passes' tables, the allocator's and the lowering's -- kept for the next
// compile, so that a compile allocates little once the workspace has grown
// to its function's size. A compile takes one from workspaces and puts it
// back when its code is made: nothing the code holds is the workspace's.
type workspace struct {
	f  Func
	bd builder
	// arrayClass is the classes of the pools' arrays of the compile's
	// request (Layout.ArrayClass), nil where arrays are not made from
	// pools.
	arrayClass []uint8
	// feat are the CPU's features the compile's code may use, nil for the
	// process's, and exitAll its request's ExitAll (Request.Features,
	// Request.ExitAll).
	feat    *wjit.Features
	exitAll bool
	// effParams is wjit.Effect's list of operands' types, kept for the
	// next instruction the interpreter's code runs (goInstr).
	effParams []module.ValueType

	values chunks[Value]
	blocks chunks[Block]
	ctls   chunks[ctl]
	vals   arena[*Value]
	blks   arena[*Block]
	i32    arena[int32]
	types  arena[Type]
	// incomplete are the blocks' incomplete phis.
	incomplete arena[incompletePhi]
	// defs are the locals' values at the blocks' ends, by block and local.
	defs grid[*Value]

	// The control flow graph's: marks by block ID (blockMarks), a work
	// list, a walk's frames, the dominator tree, the natural loops, and
	// loopDepths' cut edges, components and their lists.
	marks    []int32
	work     []*Block
	frames   []orderFrame
	dom      domTree
	loops    []natLoop
	cut      []bool
	edgeOff  []int32
	inSCC    []int32
	scc      sccs
	sccLists arena[[]*Block]

	// The passes': gvn's table, dce's dead values by ID and work list, and
	// bce's ends checked and what the walk changed of them.
	gvn     gvnTable
	dead    []bool
	dceWork []*Value
	checked bceEnds
	bceUndo [][2]uint64
	// wide is the accesses the widened checks cover (Value.Wide).
	wide     []wideCheck
	bcePaths bcePaths

	// Jump threading's: the predecessors threaded, the threaded edges,
	// the uses within a block of its values (marked with stamp), the
	// values whose uses may have changed since they were counted (marked
	// with staleStamp), the values a block's branch hangs on, each one's
	// place among them by ID, what they are on an edge and how many have
	// been evaluated, and repairPhis' variables, values at blocks' starts
	// and phis made.
	gone       []int32
	ends       threadEnds
	stamp      uint32
	localMark  []uint32
	localUses  []int32
	stale      []uint32
	staleStamp uint32
	branch     []*Value
	branchAt   []int32
	edge       []edgeValue
	edgeSteps  int
	vars       []int32
	start      startTable
	made       []madePhi

	// forwardGlobals' state, and the loops the builder made.
	fw         fwState
	fc         fcState
	ub         ubState
	loopRanges []loopRange

	gen genScratch
}

var workspaces = sync.Pool{New: func() any { return new(workspace) }}

// reset empties ws for a function to be built in it.
func (ws *workspace) reset() {
	ws.f = Func{}
	ws.bd.reset()
	ws.values.reset()
	ws.blocks.reset()
	ws.ctls.reset()
	ws.vals.reset()
	ws.blks.reset()
	ws.i32.reset()
	ws.types.reset()
	ws.incomplete.reset()
	ws.sccLists.reset()
	clear(ws.loopRanges)
	ws.loopRanges = ws.loopRanges[:0]
}

// blockMarks returns a mark for each of f's blocks, by ID, all 0. Its
// user has it until the next call.
func (ws *workspace) blockMarks(f *Func) []int32 {
	ws.marks = grown(ws.marks, int(f.nextBlock))
	clear(ws.marks)
	return ws.marks
}

// features are the CPU's features the compile's code may use.
func (ws *workspace) features() wjit.Features {
	if ws.feat != nil {
		return *ws.feat
	}
	return cpuFeatures()
}
