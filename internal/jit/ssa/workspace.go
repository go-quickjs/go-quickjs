package ssa

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/arena"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// A Workspace is the memory a compile builds in: a Func built in one
// (BuildIn) takes the Func itself, its values, their argument lists, its
// frame states and blocks, its call sites, its Entries, Inlined,
// InlineWork, Unresumed, Peeled and Unentered, and its passes' tables
// from the workspace's arenas, and Rewind takes them all back at once,
// keeping the chunks, so that a process that compiles often allocates
// little. Nothing built in a workspace may be used after its Rewind, which
// the next compile in it comes after: what a caller keeps past the
// compile it copies out first, as the VM clones InlineWork, Unresumed,
// Peeled and Unentered. A Func built without one (BuildWith) allocates its
// own, and may be kept.
//
// A workspace is one compile's at a time, and not safe for concurrent
// use: each of the JIT's compiles, a background worker's among them,
// takes one from the process's pool, under its lock (jit.GetWorkspace),
// and gives it back when its code is placed (jit.PutWorkspace,
// ReturnWorkspace), so no two compiles share one.
type Workspace struct {
	// RecordRefusals has the builds made in it record the calls they do
	// not inline and why (Func's InlineRefusals), as a report asks.
	RecordRefusals bool
	// CheckLearned has the builds made in it, and their Optimize, check
	// that no site built generic deoptimizes (checkLearned), as a build
	// with the quickjs_verify tag does: set by internal/vm's tests.
	CheckLearned bool
	// Peel, for a test, says which loops the builds made in it peel
	// (PeelMode): those peelable takes unless it says otherwise.
	Peel PeelMode
	// AskFirst, for a test, with PeelAll, names a loop whose peeled
	// iteration asks each condition the build knows there (knownBool), as
	// the loop does, whose turns know no more of what it changes than its
	// header: what peeling takes out of the loop without it and not with it
	// goes because the way into the loop decides a branch of its first turn.
	AskFirst       *PeelLoop
	values         arena.Arena[Value]
	refs           arena.Arena[*Value]
	states         arena.Arena[FrameState]
	int32s         arena.Arena[int32]
	slotNodes      arena.Arena[slotNode]
	slotKids       arena.Arena[*slotNode]
	lastStates     arena.Arena[lastState]
	blocks         arena.Arena[Block]
	blockRefs      arena.Arena[*Block]
	refLists       arena.Arena[[]*Value]
	bools          arena.Arena[bool]
	bytes          arena.Arena[uint8]
	ints           arena.Arena[int]
	caches         arena.Arena[InlineCache]
	accessors      arena.Arena[AccessorSite]
	answers        arena.Arena[siteAnswer]
	callLists      arena.Arena[[]*CallSite]
	sites          arena.Arena[CallSite]
	siteRefs       arena.Arena[*CallSite]
	slotPhis       arena.Arena[slotPhi]
	holders        arena.Arena[HolderChain]
	inlines        arena.Arena[InlineState]
	frames         arena.Arena[frame]
	frameRefs      arena.Arena[*frame]
	literalEntries arena.Arena[literalEntry]
	// funcs is the Func a build makes (buildCalls), and uintptrs,
	// entries and inlineWork its Inlined, Entries and InlineWork (Func's
	// appendUintptr, appendEntry, appendInlineWork).
	funcs      arena.Arena[Func]
	uintptrs   arena.Arena[uintptr]
	entries    arena.Arena[Entry]
	inlineWork arena.Arena[InlineWork]
	// escVirtuals, escVstates and escVstatePtrs are escape analysis's
	// objects not made (newVirtual), their states (newVstate) and each
	// object's states by block (flow's virtual.out).
	escVirtuals   arena.Arena[virtual]
	escVstates    arena.Arena[vstate]
	escVstatePtrs arena.Arena[*vstate]
	// dom is the one dominator tree dominators makes, overwritten by its
	// every call and cleared by RewindAt.
	dom domTree
	// builder is the build's builder (buildCalls), reset to its zero
	// value at the end of each build so that it keeps nothing the build
	// made alive.
	builder builder
	scratch scratch
	ready   bool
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
	w.sites.KeepBig()
	w.siteRefs.KeepBig()
	w.slotPhis.KeepBig()
	w.holders.KeepBig()
	w.inlines.KeepBig()
	w.frames.KeepBig()
	w.frameRefs.KeepBig()
	w.literalEntries.KeepBig()
	w.funcs.KeepBig()
	w.uintptrs.KeepBig()
	w.entries.KeepBig()
	w.inlineWork.KeepBig()
	w.escVirtuals.KeepBig()
	w.escVstates.KeepBig()
	w.escVstatePtrs.KeepBig()
}

// Bytes is the memory the workspace keeps between compiles: its arenas'
// chunks and its passes' scratch tables.
func (w *Workspace) Bytes() int { return w.arenaBytes() + w.scratchBytes() }

// arenaBytes is what the workspace's arenas keep.
func (w *Workspace) arenaBytes() int {
	return w.values.Bytes() + w.refs.Bytes() + w.states.Bytes() + w.int32s.Bytes() + w.slotNodes.Bytes() + w.slotKids.Bytes() + w.lastStates.Bytes() + w.blocks.Bytes() + w.blockRefs.Bytes() +
		w.refLists.Bytes() + w.bools.Bytes() + w.bytes.Bytes() + w.ints.Bytes() + w.caches.Bytes() + w.accessors.Bytes() +
		w.answers.Bytes() + w.callLists.Bytes() + w.sites.Bytes() + w.siteRefs.Bytes() + w.slotPhis.Bytes() + w.holders.Bytes() + w.inlines.Bytes() + w.frames.Bytes() + w.frameRefs.Bytes() + w.literalEntries.Bytes() + w.funcs.Bytes() +
		w.uintptrs.Bytes() + w.entries.Bytes() + w.inlineWork.Bytes() + w.escVirtuals.Bytes() + w.escVstates.Bytes() + w.escVstatePtrs.Bytes()
}

// UsedBytes is the memory the compile since the last rewind took from the
// workspace's arenas: its work, which jit's pool counts its cycles by.
func (w *Workspace) UsedBytes() int {
	return w.values.UsedBytes() + w.refs.UsedBytes() + w.states.UsedBytes() + w.int32s.UsedBytes() + w.slotNodes.UsedBytes() + w.slotKids.UsedBytes() + w.lastStates.UsedBytes() + w.blocks.UsedBytes() + w.blockRefs.UsedBytes() +
		w.refLists.UsedBytes() + w.bools.UsedBytes() + w.bytes.UsedBytes() + w.ints.UsedBytes() + w.caches.UsedBytes() + w.accessors.UsedBytes() +
		w.answers.UsedBytes() + w.callLists.UsedBytes() + w.sites.UsedBytes() + w.siteRefs.UsedBytes() + w.slotPhis.UsedBytes() + w.holders.UsedBytes() + w.inlines.UsedBytes() + w.frames.UsedBytes() + w.frameRefs.UsedBytes() + w.literalEntries.UsedBytes() + w.funcs.UsedBytes() +
		w.uintptrs.UsedBytes() + w.entries.UsedBytes() + w.inlineWork.UsedBytes() + w.escVirtuals.UsedBytes() + w.escVstates.UsedBytes() + w.escVstatePtrs.UsedBytes()
}

// scratchBytes is what the passes' scratch tables keep.
func (w *Workspace) scratchBytes() int {
	s := &w.scratch
	n := capBytes(s.shapeIDs) + capBytes(s.flags) + capBytes(s.vals) + capBytes(s.phis) + capBytes(s.ordered) + capBytes(s.compact) + capBytes(s.front) +
		capBytes(s.boxes) + capBytes(s.rest) + capBytes(s.work) + capBytes(s.first) + capBytes(s.last) +
		capBytes(s.guards) + s.liveStores.bytes() + s.liveBuilder.Bytes() +
		capBytes(s.liveWords) + capBytes(s.liveHeld) + capBytes(s.liveLeft) + capBytes(s.liveNodeWords) + capBytes(s.liveNodeAt) +
		capBytes(s.liveSets) + capBytes(s.liveLeafSets) + capBytes(s.liveLeaves) + capBytes(s.liveUseSets) + capBytes(s.liveInSets) + capBytes(s.liveOutSets) +
		capBytes(s.liveCand) + capBytes(s.liveNodeMet) + capBytes(s.liveDefAt) + capBytes(s.liveDefN) + capBytes(s.livePhiAt) + capBytes(s.liveDirty) +
		capBytes(s.livePhis) + capBytes(s.liveOps) + capBytes(s.subst) + capBytes(s.originPhis) + capBytes(s.states) + capBytes(s.resumeStates) + capBytes(s.slotOrder) + capBytes(s.slotWalk) + capBytes(s.nesting) +
		capBytes(s.phiIdx) + capBytes(s.phiFill) + capBytes(s.phiUsers) +
		capBytes(s.upvalueCand) + capBytes(s.keepUsers) + capBytes(s.keepNext) +
		capBytes(s.incomplete) + capBytes(s.frameOf) + capBytes(s.defEntries) + capBytes(s.defSpare) + capBytes(s.marks) + capBytes(s.phiArgs) + capBytes(s.dirtyLists) + capBytes(s.mergeDiff) + capBytes(s.named) + capBytes(s.intTouched) + capBytes(s.sbUses) + capBytes(s.checkAt) + capBytes(s.checkDefined) +
		capBytes(s.inlineAsked) + capBytes(s.entryPCs) + capBytes(s.stale) + capBytes(s.heapKills) +
		capBytes(s.escPlans) + capBytes(s.escUses) + capBytes(s.escSnaps) + capBytes(s.escNodeObjs) + capBytes(s.escStateObjs) + capBytes(s.escKeys) + capBytes(s.escAdds) + capBytes(s.escCur) + capBytes(s.escWork) + capBytes(s.escLeft) + capBytes(s.escEntries) + capBytes(s.escUnresumed) + capBytes(s.escUnentered) + capBytes(s.escMatNodes) +
		capBytes(s.holderAt) + capBytes(s.holderIDs) + capBytes(s.holderVals) + capBytes(s.holderSets)
	for _, l := range s.holderSets[:cap(s.holderSets)] {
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
// ended in cycle cycle, which the caller counts (jit's Workspace's
// rewind): the arenas keep what the compiles of this cycle and the one
// before needed (arena's RewindAt).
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
	w.sites.RewindAt(cycle)
	w.siteRefs.RewindAt(cycle)
	w.slotPhis.RewindAt(cycle)
	w.holders.RewindAt(cycle)
	w.inlines.RewindAt(cycle)
	w.frames.RewindAt(cycle)
	w.frameRefs.RewindAt(cycle)
	w.literalEntries.RewindAt(cycle)
	w.funcs.RewindAt(cycle)
	w.uintptrs.RewindAt(cycle)
	w.entries.RewindAt(cycle)
	w.inlineWork.RewindAt(cycle)
	w.escVirtuals.RewindAt(cycle)
	w.escVstates.RewindAt(cycle)
	w.escVstatePtrs.RewindAt(cycle)
	w.dom = domTree{}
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
	clearTo(s.defEntries, s.defUsed)
	clearTo(s.defSpare, s.defUsed)
	clearTo(s.phiArgs, s.phiArgsUsed)
	clearTo(s.stale, len(s.stale))
	s.stale = s.stale[:0]
	// The holder walks' lists, as far as the largest since the last rewind
	// wrote them: a smaller walk after it had left its values past its own.
	clearTo(s.holderVals, s.holderUsed)
	s.holderVals = s.holderVals[:0]
	for _, l := range s.holderSets[:min(s.holderUsed, cap(s.holderSets))] {
		clear(l[:cap(l)])
	}
	s.holderSets = s.holderSets[:0]
	s.holderUsed = 0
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

// appendByte is append(s, x), growing s in the workspace if there is one.
func (f *Func) appendByte(s []uint8, x uint8) []uint8 {
	if f.ws != nil {
		return f.ws.bytes.Append(s, x)
	}
	return append(s, x)
}

// appendLiteralEntry is append(s, e), growing s in the workspace if there is one.
func (f *Func) appendLiteralEntry(s []literalEntry, e literalEntry) []literalEntry {
	if f.ws != nil {
		return f.ws.literalEntries.Append(s, e)
	}
	return append(s, e)
}

// makeFrameRefs is a slice of n frame pointers from the workspace, if there is one.
func (f *Func) makeFrameRefs(n int) []*frame {
	if f.ws != nil {
		return f.ws.frameRefs.Make(n)
	}
	return make([]*frame, n)
}

// ints is n zeros: from the workspace, if the Func has one.
func (f *Func) ints(n int) []int {
	if f.ws != nil {
		return f.ws.ints.Make(n)
	}
	return make([]int, n)
}

// appendInt is append(s, x), growing s in the workspace if there is one.
func (f *Func) appendInt(s []int, x int) []int {
	if f.ws != nil {
		return f.ws.ints.Append(s, x)
	}
	return append(s, x)
}

// appendUintptr is append(s, x), growing s in the workspace if there is
// one: the Func's Inlined.
func (f *Func) appendUintptr(s []uintptr, x uintptr) []uintptr {
	if f.ws != nil {
		return f.ws.uintptrs.Append(s, x)
	}
	return append(s, x)
}

// appendEntry is append(s, x), growing s in the workspace if there is
// one: the Func's Entries.
func (f *Func) appendEntry(s []Entry, x Entry) []Entry {
	if f.ws != nil {
		return f.ws.entries.Append(s, x)
	}
	return append(s, x)
}

// appendPlace is append(s, x), growing s in the workspace if there is one:
// the Func's places.
func (f *Func) appendPlace(s []int32, x int32) []int32 {
	if f.ws != nil {
		return f.ws.int32s.Append(s, x)
	}
	return append(s, x)
}

// appendInlineWork is append(s, x), growing s in the workspace if there
// is one: the Func's InlineWork.
func (f *Func) appendInlineWork(s []InlineWork, x InlineWork) []InlineWork {
	if f.ws != nil {
		return f.ws.inlineWork.Append(s, x)
	}
	return append(s, x)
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

// callSite is c in the workspace, if the Func has one.
func (f *Func) callSite(c CallSite) *CallSite {
	var p *CallSite
	if f.ws != nil {
		p = &f.ws.sites.Make(1)[0]
	} else {
		p = new(CallSite)
	}
	*p = c
	return p
}

// oneSite is a one-element list holding c in the workspace, if the Func has one.
func (f *Func) oneSite(c CallSite) []*CallSite {
	p := f.callSite(c)
	if f.ws != nil {
		s := f.ws.siteRefs.Make(1)
		s[0] = p
		return s
	}
	return []*CallSite{p}
}

// siteOf is a one-element list holding p in the workspace, if the Func has one.
func (f *Func) siteOf(p *CallSite) []*CallSite {
	if f.ws != nil {
		s := f.ws.siteRefs.Make(1)
		s[0] = p
		return s
	}
	return []*CallSite{p}
}

// appendSlotPhi is append(s, p), growing s in the workspace if there is one.
func (f *Func) appendSlotPhi(s []slotPhi, p slotPhi) []slotPhi {
	if f.ws != nil {
		return f.ws.slotPhis.Append(s, p)
	}
	return append(s, p)
}

// int32List is n zeros: from the workspace, if the Func has one.
func (f *Func) int32List(n int) []int32 {
	if f.ws != nil {
		return f.ws.int32s.Make(n)
	}
	return make([]int32, n)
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

// int32s is n zero int32s: from the workspace, if the Func has one.
func (f *Func) int32s(n int) []int32 {
	if f.ws != nil {
		return f.ws.int32s.Make(n)
	}
	return make([]int32, n)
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

// appendLastState is append(s, x), growing s in the workspace if there is one.
func (f *Func) appendLastState(s []lastState, x lastState) []lastState {
	if f.ws != nil {
		return f.ws.lastStates.Append(s, x)
	}
	return append(s, x)
}

// appendBool is append(s, x), growing s in the workspace if there is one.
func (f *Func) appendBool(s []bool, x bool) []bool {
	if f.ws != nil {
		return f.ws.bools.Append(s, x)
	}
	return append(s, x)
}
