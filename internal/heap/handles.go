package heap

import (
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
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
	for _, val := range h.handleVals {
		v.VisitValue(val)
	}
	for _, id := range h.handleAtoms {
		v.VisitAtom(id)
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
	inUse    bool
	weakCell weak.Pointer[RootCell]
	nextFree uint32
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
	queue            *rootCleanupQueue
	drainScratch     []rootCleanupEntry
	initialGenForSet uint32 // 0 normally; tests may set near MaxUint32 for saturation tests
}

func newHostRootTable() hostRootTable {
	return hostRootTable{
		slots: make([]hostRootSlot, 1, 64),
		queue: &rootCleanupQueue{},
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
	s.inUse = true
	s.weakCell = weak.Pointer[RootCell]{}
	t.liveCount++
	t.madeSinceGoGC++
	t.made++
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
	freed := h.DrainHostRootCleanups()
	for i := 1; i < len(h.hostRoots.slots); i++ {
		s := &h.hostRoots.slots[i]
		if !s.inUse {
			continue
		}
		if s.weakCell.Value() == nil && h.hostRoots.freeSlot(uint32(i), s.gen) {
			freed++
		}
	}
	return freed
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
	if h.allocSinceGoGC >= 16<<20 && h.hostRoots.madeSinceGoGC >= 4096 {
		h.triggerBackgroundGoGC()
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
