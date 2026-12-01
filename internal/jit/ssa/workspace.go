package ssa

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/arena"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// A Workspace is the memory a runtime's compiles share, as V8 compiles in a
// zone: a Func built in one (BuildIn) takes its values, their argument
// lists, its frame states and blocks, and its passes' tables from the
// workspace's arenas, and Rewind takes them all back at once, keeping the
// chunks, so that a runtime that compiles often allocates little. Nothing
// built in a workspace may be used after its Rewind. A Func built without
// one (BuildWith) allocates its own, and may be kept.
type Workspace struct {
	values     arena.Arena[Value]
	refs       arena.Arena[*Value]
	states     arena.Arena[FrameState]
	int32s     arena.Arena[int32]
	slotNodes  arena.Arena[slotNode]
	slotKids   arena.Arena[*slotNode]
	lastStates arena.Arena[lastState]
	blocks     arena.Arena[Block]
	blockRefs  arena.Arena[*Block]
	refLists   arena.Arena[[]*Value]
	bools      arena.Arena[bool]
	bytes      arena.Arena[uint8]
	ints       arena.Arena[int]
	caches     arena.Arena[InlineCache]
	accessors  arena.Arena[AccessorSite]
	answers    arena.Arena[siteAnswer]
	callLists  arena.Arena[[]*CallSite]
	siteRefs   arena.Arena[*CallSite]
	holders    arena.Arena[HolderChain]
	inlines    arena.Arena[InlineState]
	frames     arena.Arena[frame]
	scratch    scratch
	ready      bool
	// cycle is the cycle the last compile ended in (RewindAt).
	cycle uint64
}

// init has the workspace's arenas keep the big tables a compile makes.
func (w *Workspace) init() {
	if w.ready {
		return
	}
	w.ready = true
	w.values.KeepBig()
	w.refs.KeepBig()
	w.states.KeepBig()
	w.int32s.KeepBig()
	w.slotNodes.KeepBig()
	w.slotKids.KeepBig()
	w.lastStates.KeepBig()
	w.blocks.KeepBig()
	w.blockRefs.KeepBig()
	w.refLists.KeepBig()
	w.bools.KeepBig()
	w.bytes.KeepBig()
	w.ints.KeepBig()
	w.caches.KeepBig()
	w.accessors.KeepBig()
	w.answers.KeepBig()
	w.callLists.KeepBig()
	w.siteRefs.KeepBig()
	w.holders.KeepBig()
	w.inlines.KeepBig()
	w.frames.KeepBig()
}

// Bytes is the memory the workspace keeps between compiles: its arenas'
// chunks and its passes' scratch tables.
func (w *Workspace) Bytes() int { return w.arenaBytes() + w.scratchBytes() }

// arenaBytes is what the workspace's arenas keep.
func (w *Workspace) arenaBytes() int {
	return w.values.Bytes() + w.refs.Bytes() + w.states.Bytes() + w.int32s.Bytes() + w.slotNodes.Bytes() + w.slotKids.Bytes() + w.lastStates.Bytes() + w.blocks.Bytes() + w.blockRefs.Bytes() +
		w.refLists.Bytes() + w.bools.Bytes() + w.bytes.Bytes() + w.ints.Bytes() + w.caches.Bytes() + w.accessors.Bytes() +
		w.answers.Bytes() + w.callLists.Bytes() + w.siteRefs.Bytes() + w.holders.Bytes() + w.inlines.Bytes() + w.frames.Bytes()
}

// scratchBytes is what the passes' scratch tables keep.
func (w *Workspace) scratchBytes() int {
	s := &w.scratch
	n := capBytes(s.flags) + capBytes(s.vals) + capBytes(s.phis) + capBytes(s.ordered) + capBytes(s.compact) + capBytes(s.front) +
		capBytes(s.boxes) + capBytes(s.rest) + capBytes(s.work) + capBytes(s.first) + capBytes(s.last) +
		capBytes(s.guards) + capBytes(s.liveStores) + capBytes(s.liveCands) + capBytes(s.liveFlat) +
		capBytes(s.live) + capBytes(s.liveFrom) + capBytes(s.liveWords) + capBytes(s.liveNodeWords) + capBytes(s.liveNodeAt) + capBytes(s.liveCand) + capBytes(s.liveAt) + capBytes(s.liveIn) + capBytes(s.liveOut) +
		capBytes(s.liveHead) + capBytes(s.liveCur) + capBytes(s.liveListed) + capBytes(s.liveMembers) + capBytes(s.liveEmit) + capBytes(s.liveFlags) +
		capBytes(s.liveUses) + capBytes(s.liveNodes) + capBytes(s.liveStack) + capBytes(s.subst) + capBytes(s.originPhis) + capBytes(s.states) + capBytes(s.slotOrder) + capBytes(s.slotWalk) + capBytes(s.nesting) +
		capBytes(s.phiIdx) + capBytes(s.phiFill) + capBytes(s.phiUsers) +
		capBytes(s.upvalueCand) + capBytes(s.keepUsers) + capBytes(s.keepNext) +
		capBytes(s.incomplete) + capBytes(s.frameOf) + capBytes(s.defKeys) + capBytes(s.defVals) + capBytes(s.defSpareKeys) + capBytes(s.defSpareVals) + capBytes(s.marks) + capBytes(s.phiArgs) + capBytes(s.dirtyLists) + capBytes(s.mergeDiff)
	for _, l := range s.live {
		n += capBytes(l)
	}
	return n + s.facts.bytes()
}

// capBytes is the memory s's backing array holds.
func capBytes[T any](s []T) int {
	var t T
	return cap(s) * int(unsafe.Sizeof(t))
}

// Rewind takes back everything built in the workspace: RewindAt in the
// cycle of the last compile.
func (w *Workspace) Rewind() { w.RewindAt(w.cycle) }

// RewindAt takes back everything built in the workspace by a compile that
// ended in cycle cycle, which the caller counts (jit's workClock): the
// arenas keep what the compiles of this cycle and the one before needed
// (arena's RewindAt).
func (w *Workspace) RewindAt(cycle uint64) {
	w.cycle = cycle
	w.values.RewindAt(cycle)
	w.refs.RewindAt(cycle)
	w.states.RewindAt(cycle)
	w.int32s.RewindAt(cycle)
	w.slotNodes.RewindAt(cycle)
	w.slotKids.RewindAt(cycle)
	w.lastStates.RewindAt(cycle)
	w.blocks.RewindAt(cycle)
	w.blockRefs.RewindAt(cycle)
	w.refLists.RewindAt(cycle)
	w.bools.RewindAt(cycle)
	w.bytes.RewindAt(cycle)
	w.ints.RewindAt(cycle)
	w.caches.RewindAt(cycle)
	w.accessors.RewindAt(cycle)
	w.answers.RewindAt(cycle)
	w.callLists.RewindAt(cycle)
	w.siteRefs.RewindAt(cycle)
	w.holders.RewindAt(cycle)
	w.inlines.RewindAt(cycle)
	w.frames.RewindAt(cycle)
	// The tables that hold what the compile's frames point to, which the
	// workspace is not to keep alive, as far as the compiles since the
	// last rewind wrote them (builder's scratchUsed). Past that each is
	// zero already, as every rewind clears what its compiles wrote, so a
	// rewind costs what its compiles used, not what the largest compile
	// the workspace has had made room for: cleared whole, the tables a
	// function of zlib's size had grown cost each of Typescript's
	// compiles after it 6.4 MB of clearing, 4 GB over its run.
	s := &w.scratch
	clearTo(s.frameOf, s.frameOfUsed)
	clearTo(s.incomplete, s.incompleteUsed)
	clearTo(s.defVals, s.defUsed)
	clearTo(s.defSpareVals, s.defUsed)
	clearTo(s.phiArgs, s.phiArgsUsed)
	s.frameOfUsed, s.incompleteUsed, s.defUsed, s.phiArgsUsed = 0, 0, 0, 0
	for _, m := range s.marks {
		// The builder's block it marks with, which the workspace is not
		// to keep alive.
		m.Block = nil
	}
	// The arenas keep what the recent compiles needed (arena's RewindAt);
	// the scratch tables, grown by value ID, the most any compile has. Once
	// they hold more than the arenas, a compile bigger than the recent
	// ones grew them, and they go with its chunks: what the workspace
	// keeps is what the recent compiles needed, apart from any budget.
	// Let go of whenever the arenas let go of chunks, they went where the
	// arenas had shrunk a little, and the next compiles made them again,
	// some 15 MB more in Octane run whole, for no memory given back.
	if w.scratchBytes() > w.arenaBytes() {
		w.scratch = scratch{}
	}
}

// clearTo clears t's first n entries, or all it has room for if that is
// fewer.
func clearTo[T any](t []T, n int) { clear(t[:min(n, cap(t))]) }

// BuildIn is BuildWith, building in w.
func BuildIn(w *Workspace, p *ir.Program, fb Feedback) (*Func, error) {
	return BuildInAt(w, p, fb, 0)
}

// BuildInAt is BuildIn of the code for on-stack replacement at the loop
// whose header is the interpreter's PC at (Func's FrameAt), entered there
// alone; where at is 0, of the function's code, entered at its start.
func BuildInAt(w *Workspace, p *ir.Program, fb Feedback, at int) (*Func, error) {
	w.init()
	return build(w, p, fb, at)
}

// makeAnswers is an empty list of room n, in the workspace if there is
// one.
func (f *Func) makeAnswers(n int) []siteAnswer {
	if f.ws != nil {
		return f.ws.answers.Make(n)[:0]
	}
	return make([]siteAnswer, 0, n)
}

// appendAnswer is append(s, a), growing s in the workspace if there is one.
func (f *Func) appendAnswer(s []siteAnswer, a siteAnswer) []siteAnswer {
	if f.ws != nil {
		return f.ws.answers.Append(s, a)
	}
	return append(s, a)
}

// bools is n false flags: from the workspace, if the Func has one.
func (f *Func) bools(n int) []bool {
	if f.ws != nil {
		return f.ws.bools.Make(n)
	}
	return make([]bool, n)
}

// bytes is n zero bytes: from the workspace, if the Func has one.
func (f *Func) bytes(n int) []uint8 {
	if f.ws != nil {
		return f.ws.bytes.Make(n)
	}
	return make([]uint8, n)
}

// ints is n zeros: from the workspace, if the Func has one.
func (f *Func) ints(n int) []int {
	if f.ws != nil {
		return f.ws.ints.Make(n)
	}
	return make([]int, n)
}

// callLists is n nil lists of a call's sites: from the workspace, if the
// Func has one.
func (f *Func) callLists(n int) [][]*CallSite {
	if f.ws != nil {
		return f.ws.callLists.Make(n)
	}
	return make([][]*CallSite, n)
}

// appendSite is append(s, c), growing s in the workspace if there is
// one.
func (f *Func) appendSite(s []*CallSite, c *CallSite) []*CallSite {
	if f.ws != nil {
		return f.ws.siteRefs.Append(s, c)
	}
	return append(s, c)
}

// holderChain is h in the workspace, if the Func has one.
// Allocate the fallback separately: returning &h would make the input
// escape even when it is copied into the workspace.
func (f *Func) holderChain(h HolderChain) *HolderChain {
	var p *HolderChain
	if f.ws != nil {
		p = &f.ws.holders.Make(1)[0]
	} else {
		p = new(HolderChain)
	}
	*p = h
	return p
}

// inlineState is s in the workspace, if the Func has one.
func (f *Func) inlineState(s InlineState) *InlineState {
	var p *InlineState
	if f.ws != nil {
		p = &f.ws.inlines.Make(1)[0]
	} else {
		p = new(InlineState)
	}
	*p = s
	return p
}

// newFrame is a zero frame in the workspace, if the Func has one.
func (f *Func) newFrame() *frame {
	if f.ws != nil {
		return &f.ws.frames.Make(1)[0]
	}
	return new(frame)
}

// blocksOf is a list of bs, of their number, in the workspace if the Func
// has one.
func (f *Func) blocksOf(bs ...*Block) []*Block {
	l := f.blockList(len(bs))
	copy(l, bs)
	return l
}

// appendValue is append(s, v), growing s in the workspace if there is one.
func (f *Func) appendValue(s []*Value, v *Value) []*Value {
	if f.ws != nil {
		return f.ws.refs.Append(s, v)
	}
	return append(s, v)
}

// blockList is n nil blocks: from the workspace, if the Func has one.
func (f *Func) blockList(n int) []*Block {
	if f.ws != nil {
		return f.ws.blockRefs.Make(n)
	}
	return make([]*Block, n)
}

// refLists is n nil lists of values: from the workspace, if the Func has
// one.
func (f *Func) refLists(n int) [][]*Value {
	if f.ws != nil {
		return f.ws.refLists.Make(n)
	}
	return make([][]*Value, n)
}

// appendBlock is append(s, b), growing s in the workspace if there is one.
func (f *Func) appendBlock(s []*Block, b *Block) []*Block {
	if f.ws != nil {
		return f.ws.blockRefs.Append(s, b)
	}
	return append(s, b)
}

// appendInt32 is append(s, x), growing s in the workspace if there is one.
func (f *Func) appendInt32(s []int32, x int32) []int32 {
	if f.ws != nil {
		return f.ws.int32s.Append(s, x)
	}
	return append(s, x)
}

// lastStates is n blocks' last states (builder's last), from the
// workspace if the Func has one.
func (f *Func) lastStates(n int) []lastState {
	if f.ws != nil {
		return f.ws.lastStates.Make(n)
	}
	return make([]lastState, n)
}
