package heap

import (
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/spanclock"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// --- HandleScope (rooted Go code) ---

// Handle is an index into Heap's HandleScope value stack, valid until its
// enclosing HandleScope is closed.
type Handle struct {
	idx int
}

// Get reads the rooted Value stored in this Handle.
func (hdl Handle) Get(h *Heap) Value {
	return h.handleVals[hdl.idx]
}

// Set updates the rooted Value stored in this Handle.
func (hdl Handle) Set(h *Heap, v Value) {
	h.handleVals[hdl.idx] = v
	h.handlesSeen = min(h.handlesSeen, hdl.idx)
}

// HandleScope records marks into the value and atom root stacks. Closing the
// scope restores both stacks; stale slots up to high water are cleared at GC.
type HandleScope struct {
	valMark  int
	atomMark int
}

// OpenHandleScope begins a new HandleScope on h.
func (h *Heap) OpenHandleScope() HandleScope {
	return HandleScope{
		valMark:  len(h.handleVals),
		atomMark: len(h.handleAtoms),
	}
}

// CloseHandleScope ends scope, restoring both handle stacks to their marks.
func (h *Heap) CloseHandleScope(scope HandleScope) {
	if scope.valMark < len(h.handleVals) {
		h.handleVals = h.handleVals[:scope.valMark]
		h.handlesSeen = min(h.handlesSeen, scope.valMark)
	}
	if scope.atomMark < len(h.handleAtoms) {
		h.handleAtoms = h.handleAtoms[:scope.atomMark]
	}
}

// HandleMarks returns the current lengths of the value and atom handle stacks
// (saved/restored across panic recovery or abnormal exit).
func (h *Heap) HandleMarks() (valLen, atomLen int) {
	return len(h.handleVals), len(h.handleAtoms)
}

// RestoreHandleMarks truncates both handle stacks back to (valLen, atomLen).
func (h *Heap) RestoreHandleMarks(valLen, atomLen int) {
	if valLen < len(h.handleVals) {
		h.handleVals = h.handleVals[:valLen]
		h.handlesSeen = min(h.handlesSeen, valLen)
	}
	if atomLen < len(h.handleAtoms) {
		h.handleAtoms = h.handleAtoms[:atomLen]
	}
}

// PinValue roots v in the current HandleScope.
func (h *Heap) PinValue(v Value) Handle {
	idx := len(h.handleVals)
	h.handleVals = append(h.handleVals, v)
	if len(h.handleVals) > h.handleValHigh {
		h.handleValHigh = len(h.handleVals)
	}
	return Handle{idx: idx}
}

// PinnedSince is the values pinned in scope but for its first skip, where they are
// pinned: they stay there for as long as scope is open, though more are pinned after
// them. Nobody writes into it: they are the handles themselves, of which a collection
// that has seen one does not ask again what it names.
func (h *Heap) PinnedSince(scope HandleScope, skip int) []Value {
	vals := h.handleVals[scope.valMark+skip:]
	return vals[:len(vals):len(vals)]
}

// PinRef roots a heap Ref (boxed as ObjectValue) in the current HandleScope.
func (h *Heap) PinRef(ref Ref) Handle {
	return h.PinValue(ObjectValue(ref))
}

// PinRecord roots a record number (table, id) across allocations/safepoints.
func (h *Heap) PinRecord(table RecordTable, id uint32) Handle {
	return h.PinValue(RecordValue(table, id))
}

// PinAtom roots a dynamic atom ID in the current HandleScope.
func (h *Heap) PinAtom(id uint32) {
	h.handleAtoms = append(h.handleAtoms, id)
	if len(h.handleAtoms) > h.handleAtomHigh {
		h.handleAtomHigh = len(h.handleAtoms)
	}
}

func (h *Heap) prepareAndTraceHandles(v *Visitor, mutateState bool) {
	if mutateState {
		// S1: clear stale handle slots between active len and high water.
		if h.handleValHigh > len(h.handleVals) {
			full := h.handleVals[:h.handleValHigh]
			for i := len(h.handleVals); i < h.handleValHigh; i++ {
				full[i] = Undefined
			}
			h.handleValHigh = len(h.handleVals)
		}
		if h.handleAtomHigh > len(h.handleAtoms) {
			full := h.handleAtoms[:h.handleAtomHigh]
			for i := len(h.handleAtoms); i < h.handleAtomHigh; i++ {
				full[i] = 0
			}
			h.handleAtomHigh = len(h.handleAtoms)
		}
	}
	if v.PassesSeen() {
		// What the last collection visited is old, and this one frees no atom.
		for _, val := range h.handleVals[h.handlesSeen:] {
			v.VisitValue(val)
		}
	} else {
		for _, val := range h.handleVals {
			v.VisitValue(val)
		}
		for _, id := range h.handleAtoms {
			v.VisitAtom(id)
		}
	}
	if mutateState && v.Sweeps() {
		h.handlesSeen = len(h.handleVals)
	}
}

// --- HostRoots & RootCell (docs/engine-heap-design.md, "Public values") ---

type rootCleanupEntry struct {
	slot uint32
	gen  uint32
}

// rootCleanupQueue is a standalone thread-safe queue referenced by RootCell
// cleanups. It holds NO pointer to *Heap or *Runtime so cleanups never keep
// an abandoned runtime alive.
type rootCleanupQueue struct {
	mu      sync.Mutex
	pending []rootCleanupEntry
	some    atomic.Bool // whether pending has any, for drain to read alone
	first   func()      // called for the first of them (Heap.OnDropped), on Go's goroutine for cleanups
}

func (q *rootCleanupQueue) push(slot, gen uint32) {
	q.mu.Lock()
	q.pending = append(q.pending, rootCleanupEntry{slot: slot, gen: gen})
	first := !q.some.Swap(true)
	q.mu.Unlock()
	if first && q.first != nil {
		q.first()
	}
}

func (q *rootCleanupQueue) drain(dst []rootCleanupEntry) []rootCleanupEntry {
	if !q.some.Load() {
		return dst
	}
	q.mu.Lock()
	dst = append(dst, q.pending...)
	q.pending = q.pending[:0]
	q.some.Store(false)
	q.mu.Unlock()
	return dst
}

// ClosedValue is what a RootCell knows of its value once the heap has closed,
// recorded right before Close() unmaps the cage (docs/engine-heap-design.md, "Closing a runtime").
type ClosedValue struct {
	Kind uint8
	// Neg and Words are a BigInt's, Text a string's, or an error object's name
	// and message, where they are to be had without a script's code (HasText),
	// and Stack gives that object's stack, nil for none: where it is asked
	// for, since writing it may call the host (its source maps' loader).
	Neg, HasText bool
	Text         string
	Stack        func() string
	Words        []uint64
}

// The kinds of a ClosedValue; none, of a cell that has none.
const (
	ClosedKindNone uint8 = iota
	ClosedKindString
	ClosedKindBigInt
	ClosedKindObject
	ClosedKindArray
	ClosedKindFunction
	ClosedKindSymbol
)

// RootCell is the Go-heap handle backing a public Value, vm.Root, or Realm.
// It names one slot of HostRoots by (slot, gen) and registers a Go cleanup.
type RootCell struct {
	slot     uint32
	gen      uint32
	released atomic.Bool
	cleanup  runtime.Cleanup
	closed   *ClosedValue
}

// Released reports whether Release has already been called on this cell.
func (c *RootCell) Released() bool { return c.released.Load() }

// SetClosed records v on c before the cage is unmapped.
func (c *RootCell) SetClosed(v ClosedValue) { c.closed = &v }

// ClosedKind returns the kind recorded on c before the cage was unmapped, or
// ClosedKindNone if nothing was.
func (c *RootCell) ClosedKind() uint8 {
	if v := c.Closed(); v != nil {
		return v.Kind
	}
	return ClosedKindNone
}

// Closed returns what was recorded on c before the cage was unmapped, nil if
// nothing was.
func (c *RootCell) Closed() *ClosedValue {
	if c == nil {
		return nil
	}
	return c.closed
}

type hostRootSlot struct {
	val      Value
	gen      uint32
	no       uint32 // how many had been made before it (hostRootTable.made)
	weakCell weak.Pointer[RootCell]
	nextFree uint32
	inUse    bool
}

type hostRootTable struct {
	slots            []hostRootSlot // slot 0 reserved/unused
	freeHead         uint32
	liveCount        int
	retiredCount     int
	built            map[uint32]builtRoot // by slot, what the host's realms are made of (EndBuilt)
	held             builtRoot            // of those made since the last major collection and not freed
	dropped          uint64               // the bytes of those freed since then
	madeSinceGoGC    int
	made, idle       uint64 // how many were made, all told, and by the last DroppedAtRest
	given, givenThen uint64 // how many of those made were no realm's, and by the last major collection
	freed            uint64 // how many were freed, all told
	freedOld         uint64 // of those not young when they were (isYoung)
	freedThen        uint64 // and at the last major collection, and
	heldThen         int    // how many there were then,
	alive            uint64 // and what it found alive
	own              uint64 // of which as much is known not to be what the host has dropped
	looks            bool   // the next one, or the mark that is open, is to find that (noteLook)
	known            uint32 // of the slots made before so many Go's collector has told which were dropped (noteLook)
	young            reach  // what the last mark found by none but those made since (markYoung)
	mixed            bool   // or not by them alone: it had been at older ones, which were dropped, before Go told so
	largeThen        uint64 // the large objects' and the payloads' bytes then (largeInUse)
	payloads         uint64 // the payloads' bytes at the last collection
	cycles           uint64 // the cycles asked for that had begun when last looked at (noteCycle),
	cycleAt          uint64 // how many had been made as the last did, or none's: math.MaxUint64
	cycleWas         uint64 // and as the one before it did
	seen, seenWas    uint32 // how many had been made when a cycle was last seen to have run, and at the one before (CycleSeen)
	goal             uint64 // by how much it may grow until a cycle of Go's is due (noteGoal)
	behind           bool   // it has grown past that, and the cycle is late (noteGrown)
	asked            bool   // the cycle last waited for began since the last major collection
	told             bool   // the next safepoint is to collect for what a cycle told of (Giving)
	unheard          bool   // a cycle told of nothing there, which the next turn is to hear of (Unheard)
	found, foundThen uint64 // how many Go's collector had found dropped, and by the last major collection
	madeThen         uint64 // and what had been allocated by then
	waitedAt         uint64 // what had been allocated when the host last waited for one
	queue            *rootCleanupQueue
	drainScratch     []rootCleanupEntry
	initialGenForSet uint32 // 0 normally; tests may set near MaxUint32 for saturation tests
}

func newHostRootTable() hostRootTable {
	return hostRootTable{
		slots: make([]hostRootSlot, 1, 64),
		queue: &rootCleanupQueue{},

		cycles:   gopace.Begun(),
		cycleAt:  math.MaxUint64,
		cycleWas: math.MaxUint64,
	}
}

func (t *hostRootTable) allocSlot(val Value) (uint32, uint32) {
	var idx uint32
	if t.freeHead != 0 {
		idx = t.freeHead
		t.freeHead = t.slots[idx].nextFree
		t.slots[idx].nextFree = 0
	} else {
		idx = uint32(len(t.slots))
		gen := t.initialGenForSet
		if gen == 0 {
			gen = 1
		}
		t.slots = append(t.slots, hostRootSlot{gen: gen})
	}
	s := &t.slots[idx]
	s.val = val
	s.inUse, s.no = true, uint32(t.made)
	s.weakCell = weak.Pointer[RootCell]{}
	t.liveCount++
	t.madeSinceGoGC++
	t.made++
	if !val.IsRecordNumber() {
		t.given++
	}
	return idx, s.gen
}

func (t *hostRootTable) freeSlot(idx, gen uint32) bool {
	if idx == 0 || int(idx) >= len(t.slots) {
		return false
	}
	s := &t.slots[idx]
	if !s.inUse || s.gen != gen {
		return false
	}
	if b, ok := t.built[idx]; ok {
		t.dropped += b.bytes
		if b.majors == t.held.majors {
			t.held.bytes -= b.bytes
			t.held.records -= b.records
		}
		delete(t.built, idx)
	}
	t.freed++
	if !t.isYoung(s) {
		t.freedOld++
	}
	s.inUse = false
	s.val = Undefined
	s.weakCell = weak.Pointer[RootCell]{}
	t.liveCount--
	if s.gen == math.MaxUint32 {
		// Saturated generation: never reuse this slot again (TestHeapRootSlotGeneration).
		t.retiredCount++
		return true
	}
	s.gen++
	s.nextFree = t.freeHead
	t.freeHead = idx
	return true
}

// NewHostRoot allocates a host-root slot for val and returns its RootCell.
func (h *Heap) NewHostRoot(val Value) *RootCell {
	h.DrainHostRootCleanups()
	h.noteCycle()
	idx, gen := h.hostRoots.allocSlot(val)
	cell := &RootCell{slot: idx, gen: gen}
	h.hostRoots.slots[idx].weakCell = weak.Make(cell)
	q := h.hostRoots.queue
	cell.cleanup = runtime.AddCleanup(cell, func(arg struct {
		q    *rootCleanupQueue
		slot uint32
		gen  uint32
	}) {
		arg.q.push(arg.slot, arg.gen)
	}, struct {
		q    *rootCleanupQueue
		slot uint32
		gen  uint32
	}{q: q, slot: idx, gen: gen})
	return cell
}

// OnDropped has f called, on another goroutine, as Go's collector has found the first of
// the cells dead that the host has dropped, and again once those have been let go of
// (DrainHostRootCleanups). It is set before there is any, and f keeps no runtime alive.
func (h *Heap) OnDropped(f func()) { h.hostRoots.queue.first = f }

// DroppedWaits reports whether cells were found dead whose slots have not been let go
// of yet.
func (h *Heap) DroppedWaits() bool { return h.hostRoots.queue.some.Load() }

// DroppedAtRest is what the host may have dropped of a heap that has just been
// collected, for Go's collector alone to say: all that is in use, where the host has
// been given values since this was last asked, or nothing.
func (h *Heap) DroppedAtRest() uint64 {
	t := &h.hostRoots
	if t.made == t.idle || t.liveCount == 0 {
		return 0
	}
	t.idle = t.made
	return h.inUse()
}

// noteAlive is after a major collection. What it found alive that was not before may
// be so by the host's values alone, dropped by now, and Go's collector is to find
// that (gopace's Found).
func (h *Heap) noteAlive() {
	t := &h.hostRoots
	was, unknown, onGo := t.alive, uint64(0), uint64(0) // and what of that is on Go's heap
	t.alive = h.inUse()
	switch {
	case t.looks:
		onGo = min(t.young.payloads, h.externs.goBytes)
		if unknown = min(t.young.own+onGo, t.alive); t.mixed {
			unknown, onGo = t.alive-min(t.own, t.alive), 0
		}
		t.own, t.looks = t.alive-unknown, false
	case t.given == t.givenThen:
		// All it has grown by the script keeps.
		t.own += t.alive - min(was, t.alive)
	}
	t.own, t.givenThen = min(t.own, t.alive), t.given
	t.heldThen, t.freedThen, t.asked = t.liveCount, t.freed, false
	t.foundThen, t.unheard, t.told, t.madeThen = t.found, false, false, h.madeAll()
	t.payloads = h.externs.goBytes
	t.largeThen = h.largeInUse()
	h.noteGoal()
	if !goMemory {
		// What lies on Go's heap its collector counts itself.
		alive := h.occupiedLineBytes + h.largeObjectBytes
		h.goPace.Found(alive, alive-min(unknown-min(onGo, unknown), alive), t.given)
	}
}

// noteCycle notes, before the host is given a value, whether a cycle of Go's that was
// asked for has begun since the last: of what is given from here on that cycle says
// nothing.
func (h *Heap) noteCycle() {
	t := &h.hostRoots
	if n := gopace.Begun(); n != t.cycles {
		t.cycles, t.cycleAt, t.cycleWas = n, t.made, t.cycleAt
	}
}

// CycleSeen is that a cycle of Go's has run which began after the last call. Where nobody
// asked for it, when it began is not known.
func (h *Heap) CycleSeen() {
	t := &h.hostRoots
	t.seen, t.seenWas = uint32(t.made), t.seen
}

// noteLook is that a cycle of Go's has told of what the host dropped, and that the next
// major collection, or the mark in steps that is open, is to say what of the rest is
// kept: of what was given since that cycle began it says nothing (noteAlive).
//
// A mark that is open has the host go on until it ends, and more cycles begin and end
// meanwhile. What the mark reached before one told of it stays alive, dead as it is: the
// heap had taken that for kept, 200 MB of arrays that a host had dropped, and put off
// the next cycle by as much again.
func (h *Heap) noteLook() {
	t := &h.hostRoots
	h.noteCycle()
	at := &t.cycleAt
	if gopace.Begun() != gopace.Ended() && (t.cycleWas != math.MaxUint64 || gopace.Marking()) {
		at = &t.cycleWas // the last is still under way, and was not the one that told
	}
	if t.known = t.seenWas; *at != math.MaxUint64 {
		t.known = uint32(*at)
	}
	*at = math.MaxUint64
	t.looks, t.mixed = true, h.steps.on && t.freedOld != h.steps.freedOld
}

// isYoung reports whether Go's collector has yet to tell of the slot's value whether the
// host has dropped it. A value kept while 2 billion more are given counts as such again.
func (t *hostRootTable) isYoung(s *hostRootSlot) bool { return int32(s.no-t.known) >= 0 }

// markYoung marks what the host's youngest values reach, once all else that is alive is
// marked: v's lists are empty. That is what a script does not keep, nor the host for all
// that is known.
func (h *Heap) markYoung(v *Visitor) {
	t := &h.hostRoots
	for i := 1; i < len(t.slots); i++ {
		if s := &t.slots[i]; s.inUse && t.isYoung(s) {
			v.VisitValue(s.val)
		}
	}
}

// droppedFreed reports whether what the host was found to have dropped may have been
// half or more of the heap, and MajorMinBytes: at least half of the slots there were at
// the last major collection have been freed since, and that found twice alive what is
// known to be the script's own, or kept. The major collection to come of it says what
// is (noteAlive), so that a heap that is large by itself has one for each time it
// doubles. The heap's own trigger, at up to three times what the last one found alive,
// took a host that drops arrays of 8 MB to gigabytes: each collection found those alive
// that Go had not, and set the next goal by them.
func (h *Heap) droppedFreed() bool {
	t := &h.hostRoots
	freed := t.freed - t.freedThen
	return freed != 0 && 2*freed >= uint64(t.heldThen) && h.grown() >= max(t.own, h.cfg.MajorMinBytes)
}

// noteGoal settles by how much the heap may grow with what may be the host's dropped
// values until a cycle of Go's is due for them, after a major collection and after a
// cycle of Go's, which alone change it.
func (h *Heap) noteGoal() {
	t := &h.hostRoots
	t.goal = math.MaxUint64
	if !goMemory {
		n, onGo := h.grown(), h.externs.goBytes
		dropped := min(n, onGo)
		h.goPace.MayBeDropped(dropped)
		t.goal = gopace.Goal(t.own - min(t.own, onGo-dropped))
	}
	h.noteGrown()
}

// grown is how much of the heap may be the host's dropped values: what the last major
// collection found alive beyond the script's own, and by how much the large objects and the
// payloads have grown since, of which a minor one has freed the young that died.
func (h *Heap) grown() uint64 {
	t := &h.hostRoots
	if t.given == t.givenThen {
		return t.alive - t.own
	}
	return t.alive - t.own + h.largeGrown()
}

func (h *Heap) largeGrown() uint64 {
	n := h.largeInUse()
	return n - min(n, h.hostRoots.largeThen)
}

// largeInUse is what the large objects have in use, and the payloads, which lie on Go's
// heap. A buffer that the host has dropped takes two cycles of Go's: one finds the value
// dead, and the buffer, which its object still has, alive; by that Go sets the goal of the
// next, which frees it. The payloads count as the last collection left them: most of what a
// script makes since is its own garbage, and one that makes many small buffers would be
// collected at each cycle of Go's, however little it is given.
func (h *Heap) largeInUse() uint64 { return h.largeObjectBytes + h.hostRoots.payloads }

const (
	// lookLeast is the least that large objects grow by for a major collection to be due
	// that tells what of them is alive (lookDue).
	lookLeast = 16 << 20
	// behindLeast is the least that may be the host's dropped values for it to wait. What of
	// them is on Go's heap counts a quarter: Go's own pace is for that, and where its cycles
	// get a CPU a host that drops buffers comes to less, and need not be held up. From 64 MB
	// on it took twice as long on a machine with nothing else to do.
	behindLeast = 64 << 20
	// waitMost is the longest it waits at a time.
	waitMost = 10 * time.Millisecond
)

// noteGrown is after each collection. A host is behind once what it may have dropped has
// come to the goal, and to behindLeast: the cycle asked for on the way there is late. Of
// buffers and other payloads what the hosts of all the process's heaps may have dropped
// counts, since they lie on the one heap of Go's; but a host that has less than
// MajorMinBytes here does not wait for the others.
func (h *Heap) noteGrown() {
	t := &h.hostRoots
	n := h.grown()
	onGo := min(n, h.externs.goBytes)
	here, all := n-onGo, h.goPace.MayBeDropped(onGo)
	t.behind = t.goal != math.MaxUint64 && n >= h.cfg.MajorMinBytes && here+all >= t.goal && here+all/4 >= behindLeast
}

// lookDue reports, as a large object is allocated and after a minor collection, whether a
// major one is due to tell the pace what is alive: the host has been given values since
// the last, and what it may have dropped has come to three quarters of the goal, by an
// eighth of it since then at least. By the heap's own size it comes at up to three times
// what that one found. While a cycle asked for is under way there is nothing to ask for.
func (h *Heap) lookDue() bool {
	t := &h.hostRoots
	return t.given != t.givenThen && h.largeGrown() >= max(t.goal/8, lookLeast) &&
		h.grown() >= t.goal/4*3 && !gopace.Collecting()
}

// waitDue reports whether the host is to wait for Go's collector: it is behind, and
// turns times a thirty-second of the goal, or of MajorMinBytes at the least, has been
// allocated since it last waited, so that a host of short calls does not wait at each,
// nor one whose turn leaves so much twice in it. A cycle is on a goroutine of its own,
// which may wait for a CPU while the host goes on, and takes as long as much on Go's heap
// has it take. Go's own collector has who allocates help it.
func (h *Heap) waitDue(turns uint64) bool {
	t := &h.hostRoots
	return t.behind && h.madeAll()-t.waitedAt >= turns*max(t.goal/32, h.cfg.MajorMinBytes)
}

// waitForGo waits for the cycle under way that was asked for, or asks for one, for no
// longer than waitMost, and reports whether it is over and has told of the values there
// are. One that marked before they were dropped, and has been sweeping since, tells
// nothing of them: the next is to be waited for.
func (h *Heap) waitForGo() bool {
	t := &h.hostRoots
	h.stats.CatchUps++
	if gopace.Collect(h.goGC, nil) {
		t.asked = true
	}
	start := spanclock.Now()
	over := gopace.Await(waitMost)
	h.stats.WaitedMost = max(h.stats.WaitedMost, uint64(spanclock.Now()-start))
	t.waitedAt = h.madeAll()
	if !over {
		return false
	}
	h.SweepDroppedSinceCycle()
	return t.asked || h.droppedFreed()
}

// CatchUp is called between turns, and has a host wait that is behind Go's collector
// (waitDue). It reports whether the heap was collected for what the cycle found.
func (h *Heap) CatchUp() bool {
	return h.waitDue(1) && !h.closed && h.waitForGo() && h.collectDropped()
}

// Giving is called before the host is given a value, within a turn or a call that goes
// on. told says that Go's collector may have told of values it has dropped: they are let
// go of, and the collection that is due for them (AfterGoCycle) is made at the next
// safepoint. It marks all that lives here, and so is due only once an eighth of what is
// known to be the script's own has been allocated since the last, and where any was
// dropped: a host would pay for one at each cycle that its own garbage brings. What was
// dropped is asked about again at each value until as much has been allocated: a cycle
// may end just after a collection that found all of it alive. What the script has let go
// of waits for the next turn, which hears of the cycle (Unheard). A host that is behind
// does not wait here for the next, as between turns (CatchUp): that is within a script's
// call, where every CPU may be taken.
func (h *Heap) Giving(told bool) {
	if t := &h.hostRoots; (told || t.unheard && t.found != t.foundThen) && !h.closed {
		if told {
			h.SweepDroppedHostRoots()
		}
		if t.found == t.foundThen || h.madeAll()-t.madeThen < t.own/8 {
			t.unheard = true
		} else if h.cycleTells() {
			t.told = true
			h.setDue()
		}
	}
}

// madeAll is what has been allocated, the payloads and records on Go's heap with it.
func (h *Heap) madeAll() uint64 { return h.totalAllocated + h.externAllocated }

// Unheard reports whether a cycle of Go's has run since the last major collection that
// Giving made nothing of.
func (h *Heap) Unheard() bool { return h.hostRoots.unheard }

// caughtUp is CatchUp at an allocation of a large object, in a turn that goes on: what
// the cycle found goes at the next safepoint.
func (h *Heap) caughtUp() {
	if h.waitForGo() {
		h.noteLook()
		h.bgGoGCDone.Store(true)
		h.RequestMajorGC()
	}
}

// collectDropped makes the major collection that what the host dropped goes with, a cycle
// of Go's having found it dead, or opens a mark in steps for it, and reports whether the
// turn's safepoint has nothing more to do for that.
func (h *Heap) collectDropped() bool {
	h.hostRoots.told = false
	h.SweepDroppedSinceCycle()
	h.noteLook()
	h.goStack.enter()
	open := h.steps.on
	if h.openedFor(false) {
		// Where one was open already the turn's safepoint makes a step of it: a
		// host whose every turn comes after a cycle would else see it end late, or
		// never, and Go's heap grow meanwhile.
		h.steps.cycled = open
		return !open
	}
	h.CollectMajor()
	return true
}

// DroppedFound is asked between turns while Go's collector marks, and so nothing can
// be looked for: whether what the cleanups of the cycle before tell is worth an
// AfterGoCycle as it is. A host whose turns are short and leave much, on Go's heap or
// here, had the collector mark whenever it called in.
func (h *Heap) DroppedFound() bool {
	return !h.closed && h.DrainHostRootCleanups() != 0 && h.droppedFreed()
}

// ReleaseHostRoot explicitly frees cell's slot (idempotent across copies).
func (h *Heap) ReleaseHostRoot(cell *RootCell) {
	if cell == nil {
		return
	}
	if !cell.released.CompareAndSwap(false, true) {
		return
	}
	cell.cleanup.Stop()
	h.hostRoots.freeSlot(cell.slot, cell.gen)
	runtime.KeepAlive(cell)
}

// DrainHostRootCleanups frees any slots whose Go cleanups have queued.
//
// It may be on another goroutine than the runtime's (CollectIdle), beside a method of a
// public value's that has yet to take the runtime from it. So a method that has read
// what the value names keeps the value's RootCell until it has the runtime, or is done
// (package quickjs, Value.keep).
func (h *Heap) DrainHostRootCleanups() int {
	if !h.hostRoots.queue.some.Load() {
		return 0 // most: each job of a promise asks
	}
	h.hostRoots.drainScratch = h.hostRoots.queue.drain(h.hostRoots.drainScratch[:0])
	freed := 0
	for _, e := range h.hostRoots.drainScratch {
		if h.hostRoots.freeSlot(e.slot, e.gen) {
			freed++
		}
	}
	h.hostRoots.found += uint64(freed)
	h.hostRoots.drainScratch = h.hostRoots.drainScratch[:0]
	return freed
}

// SweepDroppedHostRoots drains queued cleanups AND sweeps every active slot
// whose weak.Pointer has cleared (Rule 3: does not wait for cleanup goroutines).
//
// Not while Go's collector marks: a weak pointer read then keeps what it names
// for that cycle, and where a sweep came in each of Go's cycles no dropped cell
// was ever found dead. What the cycle finds is told by the cleanups, or by a
// sweep after it.
func (h *Heap) SweepDroppedHostRoots() int {
	if h.GoMarks != nil && h.GoMarks() {
		return h.DrainHostRootCleanups()
	}
	return h.SweepDroppedSinceCycle()
}

// SweepDroppedSinceCycle is SweepDroppedHostRoots for a caller that has just had
// Go's collector run a whole cycle (runtime.GC), and is to be told all that it
// found. So it looks though Go marks again: the next cycle, another goroutine's or
// Go's own, may have begun by now, and the cleanups may not have run. A cell that
// was found dead is told dead in that mark too. What the look keeps is what the
// host has dropped since that cycle's mark, for one cycle more, and the next cycle
// a caller has run begins after that one's end.
func (h *Heap) SweepDroppedSinceCycle() int {
	drained, freed := h.DrainHostRootCleanups(), 0
	for i := 1; i < len(h.hostRoots.slots); i++ {
		s := &h.hostRoots.slots[i]
		if !s.inUse {
			continue
		}
		if s.weakCell.Value() == nil && h.hostRoots.freeSlot(uint32(i), s.gen) {
			freed++
		}
	}
	h.hostRoots.found += uint64(freed)
	return drained + freed
}

// HostRootsLiveCount returns the number of currently active host-root slots.
func (h *Heap) HostRootsLiveCount() int { return h.hostRoots.liveCount }

// SnapshotHostRoots visits every currently live RootCell just before the cage
// is unmapped so each cell can record its post-close equality and
// conversion data. If the heap is broken (h.Broken()), snapshotting is
// skipped safely (TestHeapBrokenHeapClose).
func (h *Heap) SnapshotHostRoots(fn func(cell *RootCell, val Value)) {
	if h == nil || h.closed || h.Broken() || fn == nil {
		return
	}
	for i := 1; i < len(h.hostRoots.slots); i++ {
		s := &h.hostRoots.slots[i]
		if !s.inUse {
			continue
		}
		if c := s.weakCell.Value(); c != nil && !c.released.Load() {
			fn(c, s.val)
		}
	}
}

// triggerBackgroundGoGC has Go's collector run a cycle on a goroutine of its
// own (Rule 2 of "Values a host has dropped"), and reports false where one so
// asked for is under way.
func (h *Heap) triggerBackgroundGoGC() bool {
	if !gopace.Collect(h.goGC, func() { h.bgGoGCDone.Store(true) }) {
		return false
	}
	h.hostRoots.madeSinceGoGC = 0
	h.allocSinceGoGC = 0
	return true
}

func (h *Heap) goGC() {
	h.hostRootGoGCs.Add(1)
	if h.cfg.GoGC != nil {
		h.cfg.GoGC()
		return
	}
	runtime.GC()
}

func (h *Heap) maybeScheduleBackgroundGoGC() {
	h.tellHeld()
	inUse := h.occupiedLineBytes + h.largeObjectBytes
	if goMemory {
		inUse = 0
	}
	// A script may allocate little here and leave much on Go's heap: it looks
	// once for each MajorMinBytes more there too.
	onGo := h.onGo()
	ask := onGo >= h.lookedOnGo+h.cfg.MajorMinBytes
	if ask || onGo < h.lookedOnGo {
		h.lookedOnGo = onGo
	}
	h.nearLimit = h.goPace.Look(h.totalAllocated, inUse, ask)
	if hooks := h.cage.hooks; hooks != nil && hooks.NearLimit != nil {
		h.nearLimit = hooks.NearLimit()
	}
	if h.allocSinceGoGC >= 16<<20 && h.hostRoots.madeSinceGoGC >= 4096 {
		h.triggerBackgroundGoGC()
	}
}

// markHostRoots visits the host's values for a major collection, but for the youngest
// while they are to wait (markYoung).
func (h *Heap) markHostRoots(v *Visitor) {
	if !h.youngWait {
		h.traceHostRoots(v)
		return
	}
	t := &h.hostRoots
	for i := 1; i < len(t.slots); i++ {
		if s := &t.slots[i]; s.inUse && !t.isYoung(s) {
			v.VisitValue(s.val)
		}
	}
}

func (h *Heap) traceHostRoots(v *Visitor) {
	for i := 1; i < len(h.hostRoots.slots); i++ {
		s := &h.hostRoots.slots[i]
		if s.inUse {
			v.VisitValue(s.val)
		}
	}
}

// ForEachHostRoot invokes fn for every active host-root value currently held
// by the host. Used by memory metering so live public Values count against
// WithMemoryLimit.
func (h *Heap) ForEachHostRoot(fn func(Value)) {
	if h == nil || h.closed || fn == nil {
		return
	}
	for i := 1; i < len(h.hostRoots.slots); i++ {
		s := &h.hostRoots.slots[i]
		if s.inUse {
			fn(s.val)
		}
	}
}
