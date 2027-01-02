package heap

import (
	"math"
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"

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
	h.scopes.trace(v, mutateState)
}

// --- HostRoots & RootCell (docs/engine-heap-design.md, "Public values") ---

// ClosedError is what is known of what a script threw once it cannot be read any more, of which
// the host has an error of Go's: taken as the heap is closed, or as the value is released
// (docs/engine-heap-design.md, "Closing a runtime").
type ClosedError struct {
	// Text is an error object's name and message, where they are to be had
	// without a script's code (HasText), or a string's or a BigInt's, and Stack
	// gives the object's stack, nil for none: where it is asked for, since
	// writing it may call the host (its source maps' loader).
	Text    string
	HasText bool
	Stack   func() string
}

// RootCell is the Go-heap handle backing a public Value, vm.Root, or Realm.
// It names one slot of HostRoots by (slot, gen), and is found dead by the weak pointer of
// its group, or its own (groups.go).
type RootCell struct {
	_        [0]func() // no equality function: nobody compares two
	slot     uint32
	gen      uint32
	released atomic.Bool
	thrown   bool         // NoteThrown
	scope    bool         // it is a scope's, which its values share (scopes.go), and has no slot
	lent     uint8        // how many scopes have the value by this cell (Lend)
	holds    bool         // memory is held for the value, or values of the scope, whose bytes the host was given (SetHolds)
	closed   *ClosedError // of one thrown
	next     *RootCell    // the next of its group, a ring, or nil where it is in none; of a scope's, what it was lent
}

// Released reports whether Release has already been called on this cell.
func (c *RootCell) Released() bool { return c.released.Load() }

// Thrown reports whether c is that of an error of Go's (NoteThrown).
func (c *RootCell) Thrown() bool { return c.thrown }

// Holds reports whether memory is held for the value, whose bytes the host was given, and
// SetHolds that it is, or not any more.
func (c *RootCell) Holds() bool         { return c.holds }
func (c *RootCell) SetHolds(holds bool) { c.holds = holds }

// SetClosed records on c, which is Thrown, what is known of its value from here on.
func (c *RootCell) SetClosed(e *ClosedError) { c.closed = e }

// Closed returns what SetClosed recorded on c, or nil.
func (c *RootCell) Closed() *ClosedError {
	if c == nil {
		return nil
	}
	return c.closed
}

type hostRootSlot struct {
	val      Value
	gen      uint32
	no       uint32 // how many had been made before it (hostRootTable.made)
	nextFree uint32 // of one in use isThrown, or 0
	inUse    bool
	grouped  bool         // the cell is in a group,
	first    placeInGroup // whether it is the one that the weak pointer of that names
	judged   bool         // of one in none: the first answer of its own weak pointer is counted (groupFit)
}

// placeInGroup is whether a cell in a group is its first.
type placeInGroup uint8

const (
	notFirst placeInGroup = iota
	firstOfSome
	onlyOne // and there is no other
)

// isThrown is what the slot of an error of Go's has in the place of the next free one's number.
const isThrown = 1

const (
	rootShift = 10
	rootSlots = 1 << rootShift
	// rootsFirst is how many the first chunk begins with.
	rootsFirst = 16
)

// rootChunk is rootSlots of the table's slots. One that has none in use is let go of
// after a look (giveChunks): what the host has dropped keeps its slots until a cycle of
// Go's has told so, and the slots are alive to Go meanwhile, which lets its heap grow by
// as much again until the next. A table that only grew had a million, with a few hundred
// values alive.
type rootChunk struct {
	slots     []hostRootSlot // Go's collector finds no pointer there
	free      uint32         // the first of a list of free ones, by its place here, plus 1
	used      int            // how many are in use
	given     uint64         // how many had been made (hostRootTable.made) with the last that was given a slot here
	gen       uint32         // where the generations of the slots made here begin
	most      uint32         // the highest that one of them has come to
	saturated bool           // one has come to the end of its generations: these stay
}

// singleCell is a cell that is in no group, and the slot it was given: it is none of the
// table's once that is free, or given again.
type singleCell struct {
	_        [0]func() // no equality function, which nobody calls
	cell     weak.Pointer[RootCell]
	idx, gen uint32
}

// singlesEach is how many singleCells lie together: 8 KB.
const singlesEach = 512

// singleCells is a list of them that grows and shrinks without a copy.
type singleCells struct {
	parts []*[singlesEach]singleCell
	n     int
}

func (l *singleCells) at(i int) *singleCell { return &l.parts[i/singlesEach][i%singlesEach] }

func (l *singleCells) add(c singleCell) {
	if l.n == len(l.parts)*singlesEach {
		l.parts = append(l.parts, new([singlesEach]singleCell))
	}
	l.n++
	*l.at(l.n - 1) = c
}

// cut leaves the first n. Those behind have been cleared.
func (l *singleCells) cut(n int) {
	l.n = n
	k := (n + singlesEach - 1) / singlesEach
	clear(l.parts[k:])
	l.parts = l.parts[:k]
}

// valuesAsked is what of the values the process's sum has been told (tellValues).
type valuesAsked struct {
	_         [0]func()       // no equality function: nobody compares two
	made      uint64          // how many had been made as it was last told,
	allocated uint64          // and what had been allocated (madeAll)
	lookedAt  uint64          // what had been spent as AskOften last looked (spent)
	late      bool            // the cycle asked for is late for what has been given meanwhile (noteLate),
	until     <-chan struct{} // and the call that is to wait for it ends with that (LateUntil)
	over      bool            // or late is for the process's being over Go's limit (noteOver)
}

type hostRootTable struct {
	chunks           []rootChunk // of which the first stays; its slot 0 is not used
	slots            int         // how many all of them have
	singles          singleCells // the cells in no group, in the order their groups were broken up
	room             int         // no chunk before this one has a slot free
	liveCount        int
	thrown           int    // of which so many are errors of Go's (NoteThrown)
	took             uint64 // how many numbers were taken by groups broken up, and by no value
	retiredCount     int
	built            map[uint32]builtRoot // by slot, what the host's realms are made of (EndBuilt)
	held             builtRoot            // of those made since the last major collection and not freed
	dropped          uint64               // the bytes of those freed since then
	asks             valuesAsked
	made, idle       uint64 // how many were made, all told, and by the last DroppedAtRest
	visited          uint64 // and as the last minor collection visited those given until then (traceHostRoots)
	given, givenThen uint64 // how many of those made were no realm's, and by the last major collection
	freed            uint64 // how many were freed, all told
	freedOld         uint64 // of those not young when they were (isYoung)
	freedThen        uint64 // and at the last major collection, and
	heldThen         int    // how many there were then,
	alive            uint64 // and what it found alive
	own              uint64 // of which as much is known not to be what the host has dropped,
	doubt            uint64 // but for this, which is taken to be by how few those are (droppedOlder)
	looks            bool   // the next one, or the mark that is open, is to find that (noteLook)
	known            uint32 // of the slots made before so many Go's collector has told which were dropped (noteLook)
	young            reach  // what the last mark found by none but those made since (markYoung)
	youngs           uint64 // how many those were, and
	mean             uint64 // how much each had of it in the heap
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
	missedAt         uint32 // how many cycles are to be counted for one to have run unseen since CycleSeen (CycleMissed)
	found, foundThen uint64 // how many Go's collector had found dropped, and by the last major collection
	foundRead        uint64 // and as the last mark read the host's values: what those found since led to is alive for it
	madeThen         uint64 // and what had been allocated by then
	waitedAt         uint64 // what had been allocated when the host last waited for one
	waitedFor        uint64 // the last cycle asked for that it waited for and that went on, by its number (gopace.Ended)
	inVain           int    // how many of its waits went by, since the last cycle that ended within one
	enteredAt        uint64 // what had been allocated as the host's call began (Entered)
	lookedAt         uint64 // the cycles counted (gopace.Passed) as the slots were last looked through (LookDropped)
	when             Looks
	lookFrom         int    // the one of singles at which a look in parts goes on, 0 where none is under way,
	lookTo           int    // where the next that is kept goes to,
	lookSure         int    // how many of those are known to be kept,
	lookBegan        uint64 // and the cycles counted as it began,
	lookCycle        uint64 // and Go's then (gopace.Cycles)
	sure             int    // how many of singles the last look knew to be kept
	sawCycle         uint64 // Go's cycles as the slots were last looked through (gopace.Cycles)
	groups           rootGroups
	broke            bool // some were broken up since the last major collection
}

func newHostRootTable() hostRootTable {
	return hostRootTable{
		chunks: []rootChunk{{gen: 1}},

		cycles:   gopace.Begun(),
		cycleAt:  math.MaxUint64,
		cycleWas: math.MaxUint64,
	}
}

// at is the slot idx, nil where there is none.
func (t *hostRootTable) at(idx uint32) *hostRootSlot {
	if c := int(idx >> rootShift); c < len(t.chunks) {
		if slots := t.chunks[c].slots; int(idx%rootSlots) < len(slots) {
			return &slots[idx%rootSlots]
		}
	}
	return nil
}

func (t *hostRootTable) allocSlot(val Value) (uint32, uint32) {
	c := &t.chunks[t.room]
	if c.free == 0 {
		c = t.nextRoom()
	}
	at := c.free - 1
	s := &c.slots[at]
	c.free = s.nextFree
	c.used++
	s.val, s.no, s.nextFree, s.inUse, s.grouped, s.first = val, uint32(t.made), 0, true, true, notFirst
	t.liveCount++
	t.made++
	c.given = t.made
	if !val.IsRecordNumber() {
		t.given++
	}
	return uint32(t.room)<<rootShift + at, s.gen
}

// nextRoom has room be the first chunk with a slot free, making slots if none has.
func (t *hostRootTable) nextRoom() *rootChunk {
	for t.chunks[t.room].free == 0 && len(t.chunks[t.room].slots) == rootSlots {
		if t.room++; t.room == len(t.chunks) {
			t.chunks = append(t.chunks, rootChunk{gen: 1})
		}
	}
	c := &t.chunks[t.room]
	if c.free != 0 {
		return c
	}
	// The first grows to its size, for most runtimes of a host with many are given next to
	// nothing.
	n, size := len(c.slots), rootSlots
	if t.room == 0 {
		size = max(rootsFirst, min(2*n, rootSlots))
	}
	slots := make([]hostRootSlot, size)
	copy(slots, c.slots)
	for i := n; i < size; i++ {
		slots[i].gen, slots[i].nextFree = c.gen, uint32(i+2)
	}
	slots[size-1].nextFree = 0
	c.slots, c.free = slots, uint32(n+1)
	t.slots += size - n
	if t.room == 0 && n == 0 {
		c.free = 2 // no cell has the slot 0
	}
	return c
}

// freeBuilt is freeSlot's of what the value in the slot idx is made of, if that is noted.
func (t *hostRootTable) freeBuilt(idx uint32) {
	b, ok := t.built[idx]
	if !ok {
		return
	}
	t.dropped += b.bytes
	if b.majors == t.held.majors {
		t.held.bytes -= b.bytes
		t.held.records -= b.records
	}
	delete(t.built, idx)
}

func (h *Heap) freeSlot(idx, gen uint32) bool {
	t := &h.hostRoots
	s := t.at(idx)
	if s == nil || !s.inUse || s.gen != gen {
		return false
	}
	if len(t.built) != 0 {
		t.freeBuilt(idx)
	}
	t.freed++
	if !t.isYoung(s) {
		t.freedOld++
		if h.steps.on && !h.busy { // a collection that panicked may have left the value half looked at
			h.steps.freedBytes += h.bytesOf(s.val)
		}
	}
	c, at := &t.chunks[idx>>rootShift], idx%rootSlots
	if !s.grouped {
		t.groups.single--
	}
	if s.nextFree == isThrown {
		t.thrown--
	}
	s.inUse, s.grouped = false, false
	s.val = Undefined
	t.liveCount--
	c.used--
	if s.gen == math.MaxUint32 {
		// Saturated generation: never reuse this slot again (TestHeapRootSlotGeneration).
		t.retiredCount++
		c.saturated = true
		return true
	}
	s.gen++
	c.most = max(c.most, s.gen)
	s.nextFree = c.free
	c.free = at + 1
	t.room = min(t.room, int(idx>>rootShift))
	return true
}

// bytesOf is what v has by itself, and its elements and properties with it, whatever
// else it refers to.
func (h *Heap) bytesOf(v Value) uint64 {
	if !v.IsHeapRef() {
		return 0
	}
	n := h.AllocSize(v.Ref()) + h.PayloadBytes(v.Ref())
	if v.IsObject() {
		elems, props := h.StoresOf(v.Ref())
		for _, s := range [...]Ref{elems, props} {
			if s != RefNull {
				n += h.AllocSize(s)
			}
		}
	}
	return n
}

// giveChunks lets go of the chunks that have no slot in use. The slots that take their
// place later begin where the generations of these have come to: a cell that names one of
// these names none of those.
func (t *hostRootTable) giveChunks() {
	for i := 1; i < len(t.chunks); i++ {
		if c := &t.chunks[i]; c.used == 0 && c.slots != nil && !c.saturated {
			t.slots -= len(c.slots)
			t.chunks[i] = rootChunk{gen: max(c.gen, c.most)}
		}
	}
}

// NewHostRoot allocates a host-root slot for val and returns its RootCell.
func (h *Heap) NewHostRoot(val Value) *RootCell {
	h.noteCycle()
	idx, gen := h.hostRoots.allocSlot(val)
	cell := &RootCell{slot: idx, gen: gen}
	h.join(idx, cell)
	if h.hostRoots.groups.toBreak() {
		h.breakSome(1)
	}
	return cell
}

// leadOn reports whether what values led to that Go's collector has found dropped may be there
// still: those found since the last mark read the host's values, for it finds that alive, and
// while that mark is open those it did not read any more, for it has freed nothing yet.
func (t *hostRootTable) leadOn() bool { return t.found != t.foundRead || t.found != t.foundThen }

// DroppedWaits reports whether cells have been found dead and what they led to may be there
// still, or may be found so by the next cycle of Go's, since groups were broken up.
func (h *Heap) DroppedWaits() bool { return h.hostRoots.leadOn() || h.hostRoots.broke }

// FoundDropped reports whether what values found dropped led to may be there still, in a heap
// of which most or more is in use.
func (h *Heap) FoundDropped(most uint64) bool { return h.hostRoots.leadOn() && h.inUse() >= most }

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
	t.doubt = 0
	t.alive = h.inUse()
	switch {
	case t.looks:
		onGo = min(t.young.payloads, h.externs.goBytes)
		if unknown = min(t.young.own+onGo, t.alive); t.mixed {
			part := h.droppedOlder(t.alive - unknown)
			t.doubt = t.alive - unknown - part
			unknown += part
		}
		t.own, t.looks = t.alive-unknown, false
	case t.given == t.givenThen:
		// All it has grown by the script keeps.
		t.own += t.alive - min(was, t.alive)
	}
	t.own, t.givenThen = min(t.own, t.alive), t.given
	if t.youngs != 0 {
		t.mean = t.young.own / t.youngs
	}
	t.heldThen, t.freedThen, t.asked = t.liveCount, t.freed, false
	t.foundThen, t.unheard, t.told, t.madeThen = t.found, false, false, h.madeAll()
	h.passedBy = false
	t.payloads, t.broke = h.externs.goBytes, false
	t.largeThen = h.largeInUse()
	h.noteGoal()
	if !goMemory {
		// What lies on Go's heap its collector counts itself.
		alive := h.occupiedLineBytes + h.largeObjectBytes
		h.goPace.Found(alive, alive-min(unknown-min(onGo, unknown), alive), t.given)
	}
}

// droppedOlder is how much is taken for the dropped ones' of the n bytes that the mark in
// steps which has just ended found alive by the host's older values, of which some were
// dropped after it had read them (mixed). Which of them led to what it does not say. So each
// has as much as any other, or the dropped ones what they have by themselves (bytesOf),
// where that is more. All n were taken for dropped once, and a host that keeps its last
// thousands of small values, and so drops some in each mark, had a major collection for
// each cycle of Go's. Where more may depend on it, all n are again (takeNone).
func (h *Heap) droppedOlder(n uint64) uint64 {
	m := &h.steps
	freed := h.hostRoots.freedOld - m.freedOld
	part := uint64(float64(n) * float64(freed) / float64(max(m.older, 1)))
	return min(max(part, m.freedBytes), n)
}

// takeNone is that none of what the host's older values lead to is taken for kept any more
// that may be a dropped one's (droppedOlder): where memory is short, and where the host has
// had Go collect to have back what it dropped, a major collection is due as soon as if one
// of them led to all there is.
func (h *Heap) takeNone() {
	t := &h.hostRoots
	t.own, t.doubt = t.own-t.doubt, 0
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
	t.groups.marked, t.groups.armed = max(t.groups.marked, t.groups.armed), t.made
	t.missedAt = uint32(gopace.Passed()) + 2
}

// CycleMissed reports whether a cycle of Go's has run since the last call of CycleSeen that
// its caller has not seen: two have been counted since, between which lies the whole mark of
// one. The first may be the one that was seen, counted late.
func (h *Heap) CycleMissed() bool { return h.hostRoots.missed(uint32(gopace.Counted())) }

// missed is CycleMissed with counted cycles counted. The count's low 32 bits come round:
// which of two is the later is by how far apart they are.
func (t *hostRootTable) missed(counted uint32) bool { return int32(counted-t.missedAt) >= 0 }

// CycleCounted is CycleSeen where CycleMissed told: of what is counted from now on the next
// is one more.
func (h *Heap) CycleCounted() {
	h.CycleSeen()
	h.hostRoots.missedAt--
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
//
// Of a group that was found alive one value is kept, and nothing is known of the others, nor
// which it is: all of them are young until each has been told of by itself. Taken for kept,
// what they have would put off the cycle that is to tell (Values.Own), so that more would lie
// in the next groups, and so on up: by the gigabyte for a host that kept one array in five.
func (t *hostRootTable) isYoung(s *hostRootSlot) bool {
	return s.grouped && s.first != onlyOne || int32(s.no-t.known) >= 0
}

// markYoung marks what the host's youngest values reach, once all else that is alive is
// marked: v's lists are empty. That is what a script does not keep, nor the host for all
// that is known.
func (h *Heap) markYoung(v *Visitor) {
	t := &h.hostRoots
	n := uint64(0)
	for c := range t.chunks {
		slots := t.chunks[c].slots
		for i := range slots {
			if s := &slots[i]; s.inUse && t.isYoung(s) {
				v.VisitValue(s.val)
				n++
			}
		}
	}
	t.youngs = n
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
		t.goal = gopace.Goal(t.own-min(t.own, onGo-dropped), 0)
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
	// tryAgain is how many cycles after one that went on a call's end waits again, once two
	// in a row have. Beside threads that have the CPU all the while a host waited 1.65 s of
	// its 5.2 at every cycle, 0.27 at each eighth and 0.16 and 0.12 at each sixteenth and
	// thirty-second, and it is to find soon that they are gone.
	tryAgain = 8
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
	t.behind = !h.cfg.NoWaits && t.goal != math.MaxUint64 && n >= h.cfg.MajorMinBytes && here+all >= t.goal && here+all/4 >= behindLeast
}

// lookDue reports, as a large object is allocated and after a minor collection, whether a
// major one is due to tell the pace what is alive: the host has been given values since
// the last, and what it may have dropped has come to the goal, by an eighth of it since then
// at least. By the heap's own size it comes at up to three times what that one found. While a
// cycle asked for is under way there is nothing to ask for.
//
// The pace asks for a cycle once what that collection finds comes to three quarters of the goal.
// It frees some of what there was. Were it due at three quarters itself, it would stay below
// them, and have no cycle asked for, and another be due an eighth of the goal later.
func (h *Heap) lookDue() bool {
	t := &h.hostRoots
	return t.given != t.givenThen && h.largeGrown() >= max(t.goal/8, lookLeast) &&
		h.grown() >= t.goal && !gopace.Collecting()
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
	if h.goPace.Collect(h.goGC, nil) {
		t.asked = true
	}
	start := spanclock.Now()
	over := gopace.Await(waitMost)
	h.stats.WaitedMost = max(h.stats.WaitedMost, uint64(spanclock.Now()-start))
	t.waitedAt = h.madeAll()
	if !over {
		t.waitedFor = gopace.Ended() + 1
		t.inVain++
		return false
	}
	t.inVain = 0
	h.SweepDroppedSinceCycle()
	return t.asked || h.droppedFreed()
}

// CatchUp is called between turns, and has a host wait that is behind Go's collector
// (waitDue). It reports whether the heap was collected for what the cycle found.
func (h *Heap) CatchUp() bool {
	return h.waitDue(1) && !h.closed && h.waitForGo() && h.collectDropped()
}

// Behind reports whether the host is behind Go's collector (noteGrown, noteLate), and so whether
// CatchUpCalled is to be asked.
func (h *Heap) Behind() bool { return h.hostRoots.behind || h.hostRoots.asks.late }

// CatchUpCalled is CatchUp as a call of the host's ends that no other is under. A host that
// makes its values without a script comes to no turn, and had Go's collector as far behind
// as the CPUs others left it. Only a call that has allocated waits, so that reading costs
// nobody a wait, and none for a cycle that was waited for before. A host of which Go has
// found nothing dropped yet may be one that keeps all it is given, and does not wait. Where
// others have the CPU no cycle ends within a wait, which gains nothing then: after two in a
// row it is tried at every so many cycles alone.
//
// Where a cycle is late for the values themselves it lets that mark instead (giveWay).
func (h *Heap) CatchUpCalled() bool {
	t := &h.hostRoots
	if t.asks.late {
		until := t.asks.until
		t.asks.late, t.asks.until = false, nil
		cycles := gopace.Cycles() // until it has marked, or swept if it had marked before
		h.giveWay(func() bool { return gopace.Collecting() && gopace.Cycles() == cycles }, until, nil)
		return false // one wait a call
	}
	if t.found == 0 || h.madeAll() == t.enteredAt || gopace.Collecting() && gopace.Ended()+1 == t.waitedFor ||
		t.inVain > 1 && gopace.Ended()+1 < t.waitedFor+tryAgain {
		return false
	}
	return h.CatchUp()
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
		h.LookSoon()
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

// DroppedFound is asked while Go's collector marks, when a look is seldom made (mayLook):
// whether there was one, of what the cycles before have found, and is worth an AfterGoCycle
// as it is. A host whose turns are short and leave much, on Go's heap or here, had the
// collector mark whenever it called in.
func (h *Heap) DroppedFound() bool {
	return !h.closed && h.SweepDroppedHostRoots() != 0 && h.droppedFreed()
}

// ReleaseHostRoot explicitly frees cell's slot (idempotent across copies).
func (h *Heap) ReleaseHostRoot(cell *RootCell) {
	if cell == nil {
		return
	}
	if !cell.released.CompareAndSwap(false, true) || h.closed || cell.lent != 0 {
		return // or the last scope that has it does the rest (CloseScope)
	}
	h.letGo(cell)
}

// letGo is the rest of ReleaseHostRoot.
func (h *Heap) letGo(cell *RootCell) {
	if s := h.hostRoots.at(cell.slot); s != nil && s.inUse && s.gen == cell.gen && s.grouped && s.first == notFirst {
		cell.leave()
	}
	h.freeSlot(cell.slot, cell.gen)
	runtime.KeepAlive(cell)
}

// SweepDroppedHostRoots lets go of what the host has dropped, as far as Go's collector has
// found it dead, and returns how many values that were. While Go marks it may look for
// nothing (mayLook).
//
// It may be on another goroutine than the runtime's (CollectIdle), beside a method of a
// public value's that has yet to take the runtime from it. So a method that has read
// what the value names keeps the value's RootCell until it has the runtime, or is done
// (package quickjs, Value.keep).
func (h *Heap) SweepDroppedHostRoots() int {
	if h.hostRoots.liveCount == 0 || !h.mayLook(gopace.Passed()) {
		return 0
	}
	return h.SweepDroppedSinceCycle()
}

// Looks says when weak pointers may be read that are to tell what has been dropped. The
// zero value is ready.
//
// A weak pointer read while Go's collector marks keeps what it names for that cycle: where
// a look came in each of Go's cycles no dropped cell was ever found dead. So most looks are
// between two marks. But a host may come by in marks alone, beside a goroutine that
// allocates all the time. So a look may be in a mark, though not before the whole mark of
// another cycle has gone by since the last one, wherever that was. What a look in a mark has
// kept that cycle finds dead; and who looks between marks looks in none.
type Looks struct {
	at uint64 // how many cycles are to be counted for one in a mark
}

// May reports whether there may be a look now, passed cycles of Go's having been counted
// (gopace.Passed). marks says that Go marks, or may.
func (l *Looks) May(passed uint64, marks bool) bool {
	if l.at == 0 {
		l.at = passed + 2
	}
	return !marks || passed >= l.at
}

// Made is that there has been one, or a part of one.
func (l *Looks) Made() { l.at = gopace.Passed() + 2 }

// mayLook reports whether the slots may be looked through now (Looks).
func (h *Heap) mayLook(passed uint64) bool {
	return h.hostRoots.when.May(passed, h.GoMarks != nil && h.GoMarks())
}

// looked is that the slots have all been looked through, which was begun with passed cycles
// counted, and as Go had ended cycles of them.
func (h *Heap) looked(passed, cycles uint64) {
	t := &h.hostRoots
	t.lookedAt, t.sawCycle = passed, cycles
	g := &t.groups
	another := g.way.looked(uint32(t.made), wayCount{t.made - t.took, g.weaks, h.madeAll()})
	t.beginLook()
	t.when.Made()
	if another {
		g.most, g.fit = groupMost, groupFit{}
	} else if !g.way.halves {
		g.most = g.fit.best(g.most)
	}
	g.noteWeaks(t.made-t.took, t.took)
	g.noteMarked(t.made, passed)
	t.giveChunks()
	h.tellValues()
}

// sawAll reports whether no mark has ended since the last look, passed cycles being counted
// now and cycles ended: a cycle is told of (gopace.Passed) some time after its mark's end, and
// a look between the two has seen what it found. That is noted, so that nobody asks again
// until the next one is told of: to read how many have ended takes a lock of the process's,
// for which the scripts of a few runtimes would wait at each safepoint until then.
func (t *hostRootTable) sawAll(passed, cycles uint64) bool {
	if t.sawCycle != cycles {
		return false
	}
	t.lookedAt = passed
	return true
}

// SweepDroppedSinceCycle is SweepDroppedHostRoots for a caller that has just had
// Go's collector run a whole cycle (runtime.GC), and is to be told all that it
// found. So it looks though Go marks again: the next cycle, another goroutine's or
// Go's own, may have begun by now. A cell that
// was found dead is told dead in that mark too. What the look keeps is what the
// host has dropped since that cycle's mark, for one cycle more, and the next cycle
// a caller has run begins after that one's end.
func (h *Heap) SweepDroppedSinceCycle() int {
	passed, cycles := gopace.Passed(), gopace.Cycles()
	if h.hostRoots.sawAll(passed, cycles) {
		return 0
	}
	h.hostRoots.beginLook()
	freed := h.lookAtGroups()
	n, _ := h.freeDropped(math.MaxInt)
	h.looked(passed, cycles)
	return freed + n
}

// lookEach is how many cells in no group are looked at at a time by LookDropped: some 50
// microseconds of reading weak pointers.
const lookEach = 8192

// beginLook has a look at the cells in no group begin with the first of them.
func (t *hostRootTable) beginLook() { t.lookFrom, t.lookTo, t.lookSure, t.groups.way.old = 0, 0, 0, 0 }

// LookDropped looks through a part of the slots, where a cycle of Go's has ended since they
// were last looked through, or else breaks up a few groups that are to be. It returns how
// many slots it let go of, and whether there is more to do now.
func (h *Heap) LookDropped() (freed int, more bool) {
	t := &h.hostRoots
	if t.liveCount == 0 || h.closed {
		return 0, false
	}
	passed := gopace.Passed()
	if passed == t.lookedAt || !h.mayLook(passed) || t.lookFrom == 0 && t.sawAll(passed, gopace.Cycles()) {
		h.breakSome(4)
		return 0, t.groups.toBreak()
	}
	if t.lookFrom == 0 {
		t.lookBegan, t.lookCycle = passed, gopace.Cycles()
		t.beginLook()
		freed = h.lookAtGroups()
	}
	n, all := h.freeDropped(lookEach)
	if freed += n; all {
		h.looked(t.lookBegan, t.lookCycle)
		return freed, t.groups.toBreak()
	}
	return freed, true
}

// LookSoon has the next safepoint look through the slots, and the host's next call or read
// come to one. It may be called on any goroutine.
func (h *Heap) LookSoon() {
	h.bgGoGCDone.Store(true)
	h.wait()
}

// CycleWaits reports whether a cycle of Go's has ended since the slots were looked through,
// where there are any.
func (h *Heap) CycleWaits() bool {
	return h.hostRoots.liveCount != 0 && gopace.Passed() != h.hostRoots.lookedAt
}

// single is e's slot, or nil where it is e's no more.
func (t *hostRootTable) single(e *singleCell) *hostRootSlot {
	if s := t.at(e.idx); s != nil && s.inUse && !s.grouped && s.gen == e.gen {
		return s
	}
	return nil
}

// freeDropped frees the slots of those cells in no group that are dead, of the next n from
// lookFrom on, and reports whether it has come to the last. Those that are kept move up to
// where there were others, and the places they leave are cleared: a look that ends early,
// for another that begins anew, leaves none there twice.
func (h *Heap) freeDropped(n int) (freed int, all bool) {
	t := &h.hostRoots
	g := &t.groups
	told := g.told(h.GoMarks != nil && h.GoMarks())
	for ; t.lookFrom < t.singles.n && n > 0; n-- {
		at := t.singles.at(t.lookFrom)
		t.lookFrom++
		e := *at
		*at = singleCell{}
		s := t.single(&e)
		if s == nil {
			continue
		}
		dead, known := e.cell.Value() == nil, int32(s.no-uint32(told)) < 0
		if !s.judged && (dead || known) {
			s.judged = true
			g.fit.cell(s.no, !dead)
			if !g.way.halves && !dead {
				g.way.came[0]++
			}
		}
		if dead {
			h.freeSlot(e.idx, e.gen)
			freed++
			continue
		}
		if known {
			g.way.known(s.no)
			t.lookSure++
		}
		*t.singles.at(t.lookTo) = e
		t.lookTo++
	}
	t.found += uint64(freed)
	if t.lookFrom < t.singles.n {
		return freed, false
	}
	t.singles.cut(t.lookTo)
	t.sure = t.lookSure
	return freed, true
}

// HostRootsLiveCount returns the number of currently active host-root slots.
func (h *Heap) HostRootsLiveCount() int { return h.hostRoots.liveCount }

// NoteThrown notes that cell, the last that was given, is that of what a script threw and the
// host has as an error of Go's, whose text it may ask for once the heap is closed (VisitThrown).
// The slot says so, and the group, whose weak pointer finds the cell.
func (h *Heap) NoteThrown(cell *RootCell) {
	t := &h.hostRoots
	t.thrown++
	cell.thrown = true
	t.at(cell.slot).nextFree = isThrown
	if n := len(t.groups.list); n != 0 {
		t.groups.list[n-1].thrown = true // if its group is not broken up by now
	}
}

// VisitThrown visits what was thrown of which the host has an error of Go's yet, just before the
// heap is closed: no other value is readable after it, and a host that has no error has none
// visited and no weak pointer asked. What the host has dropped since Go's last cycle is visited
// too, where it is in a group with what it has not. Such a group is cut up, so that an error
// that is kept holds no other's text. A broken heap's are not visited (TestErrorsOfABrokenHeap).
func (h *Heap) VisitThrown(fn func(cell *RootCell, val Value)) {
	if h == nil || h.closed || h.Broken() {
		return
	}
	t := &h.hostRoots
	for _, l := range [...]*groupList{&t.groups.groupList, &t.groups.halves} {
		for i := len(l.list) - 1; i >= 0 && t.thrown > 0; i-- {
			e := &l.list[i]
			if !e.thrown {
				continue
			}
			first := e.group.Value()
			if first == nil {
				continue
			}
			for cell, last := first.next, false; !last; {
				if s := t.at(cell.slot); cell.thrown && s != nil && s.inUse && s.gen == cell.gen {
					fn(cell, s.val)
					t.thrown--
				}
				last = cell == first
				cell.next, cell = nil, cell.next
			}
			runtime.KeepAlive(first)
		}
	}
	for i := 0; i < t.singles.n && t.thrown > 0; i++ {
		e := *t.singles.at(i)
		if s := t.single(&e); s != nil && s.nextFree == isThrown {
			if cell := e.cell.Value(); cell != nil {
				fn(cell, s.val)
			}
			t.thrown--
		}
	}
	t.thrown = 0
}

// letGo lets go of all slots, of a heap that is closed. What was counted stays.
func (t *hostRootTable) letGo() {
	if len(t.chunks[0].slots) == 0 {
		return // none was ever given, or they are let go of
	}
	t.chunks, t.slots, t.room, t.liveCount, t.thrown = []rootChunk{{gen: 1}}, 0, 0, 0, 0
	t.singles, t.built = singleCells{}, nil
	t.lookFrom, t.lookTo, t.lookSure, t.sure = 0, 0, 0, 0
	t.groups.groupList, t.groups.halves = groupList{}, groupList{}
	t.groups.filling, t.groups.single, t.groups.sure = false, 0, 0
}

// triggerBackgroundGoGC has Go's collector run a cycle on a goroutine of its
// own (Rule 2 of "Values a host has dropped"), and reports false where one so
// asked for is under way.
func (h *Heap) triggerBackgroundGoGC() bool {
	return h.goPace.Next(h.goGC, h.LookSoon)
}

// values is the sum that h's values count in.
func (h *Heap) values() *gopace.Values {
	if h.cfg.Values != nil {
		return h.cfg.Values
	}
	return &gopace.AllValues
}

// tellValues tells the process's sum of the values given since the last time, with what was
// allocated since, and what all there are take.
//
// What was allocated counts for what may be dropped with a value. So a script that gives its
// host nothing has no cycle made for it here; and a value counts for no more than groupBytes
// of it, as one that is given after hours of a script's work.
func (h *Heap) tellValues() {
	t := &h.hostRoots
	a := &t.asks
	made, bytes := t.made-a.made, uint64(0)
	if made != 0 {
		all := h.madeAll()
		bytes = min(all-a.allocated, made*groupBytes) + made*t.weight()
		a.made, a.allocated = t.made, all
	}
	h.values().Tell(h.goPace, made, bytes, gopace.ValuesHeld{
		Kept:    uint64(t.kept()) * (cellBytes + weakBytes),
		Unknown: t.unknownBytes(),
		Objects: objectLeast * uint64(max(0, t.liveCount-t.kept())),
		Own:     t.counted(),
	}, h.GoMarks)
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
	if h.nearLimit && h.hostRoots.doubt != 0 {
		h.takeNone()
		h.noteGoal()
	}
	h.askForValues()
}

// What a value given to the host costs outside the heap. Go's collector alone gives it back,
// and it sees of what it is to give back only what a cycle has found dead, while each has to
// take most of the values for alive that were given since the last.
const (
	cellBytes = uint64(unsafe.Sizeof(RootCell{}) + unsafe.Sizeof(hostRootSlot{}))
	// weakBytes is a weak pointer's: the handle, Go's record of it beside the object, and
	// what has it here.
	weakBytes = 64 + uint64(unsafe.Sizeof(singleCell{}))
	// objectLeast is what a value takes in the heap, at the least to speak of.
	objectLeast = 64
)

const (
	// askLeast and askValues are the least bytes and values given for a cycle to be due for
	// them: the floor of the distance (valuesDistance).
	askLeast, askValues = 16 << 20, 4096
	// askEvery is how much is spent (spent) from one look whether a cycle is due to the next.
	askEvery = groupBytes / 8
	// lateLeast is the least that may be dropped for a cycle to be late.
	lateLeast = 24 << 20
	// askAgain is how much more there is for the distance to be reckoned again, which reads
	// Go's figures and goes through the chunks.
	askAgain = 1 << 20
)

// weight is what a value costs outside the heap, with its share of the weak pointers.
func (t *hostRootTable) weight() uint64 { return cellBytes + t.groups.share }

// kept is how many values at the least the last look knew to be kept: those in no group, and
// one of each group that it has found alive.
func (t *hostRootTable) kept() int {
	if !t.groups.way.halves {
		return t.sure // the groups are broken up before the next cycle
	}
	return t.sure + t.groups.sure
}

// unknownBytes is what the values have outside the heap that are not known to be kept, and
// the room between them.
func (t *hostRootTable) unknownBytes() uint64 {
	g := &t.groups
	n := uint64(t.slots)*uint64(unsafe.Sizeof(hostRootSlot{})) +
		uint64(t.liveCount)*uint64(unsafe.Sizeof(RootCell{})) +
		uint64(len(t.singles.parts))*uint64(unsafe.Sizeof([singlesEach]singleCell{})) +
		uint64(cap(g.list)+cap(g.halves.list))*uint64(unsafe.Sizeof(groupEntry{})) +
		uint64(len(g.list)+len(g.halves.list)+t.singles.n)*64
	return n - min(n, uint64(t.kept())*(cellBytes+weakBytes))
}

// valuesDistance is how many bytes of values, and of what was allocated with them, all hosts
// of the process may be given from the beginning of one of Go's marks until the next is due
// for them: as much as lives on all heaps, by GOGC, as Go's own goal has it, but for what may
// have been dropped of the values, which that goal counts as alive, whichever heap's they
// are; twice what the values cost that are known to be kept, for where one is kept for longer
// than the distance each group is broken up that has one, which costs several times what
// giving a value does; and askLeast.
//
// Of what a heap keeps less counts where the values its host is given are large (counted).
//
// With GOGC=off it is askLeast, and no cycle is ever late.
func (h *Heap) valuesDistance() (dist uint64, paced bool) {
	all := h.values().Held()
	goal := gopace.Goal(all.Own, all.Unknown)
	if goal == math.MaxUint64 {
		return askLeast, false
	}
	return max(goal, 2*all.Kept, askLeast), true
}

// counted is how much of what the heap keeps counts in the distance: all of it where the values
// that its host is given are small, half where they are large, and in between by a straight line
// from the one to the other. How large they are is what the youngest led to at the last major
// collection, and nothing else did, be it one array or a tree.
//
// Several distances of dropped values lie there before the last of them is found: those of the
// groups that the mark before found alive, those given since, and what the heap's own
// collection has to come for. A cycle sooner has less of them lie there. What it costs goes by
// how many values there are: beside giving a large one, which has to be made, that is little,
// beside giving a small one it is most of all there is.
func (t *hostRootTable) counted() uint64 {
	const small, large = 256, 1024
	return t.own - t.own/2/(large-small)*(min(max(t.mean, small), large)-small)
}

// spent is what has been allocated, and the values given, by what they cost: a host that
// only reads is given values for which nothing is allocated here.
func (h *Heap) spent() uint64 { return h.madeAll() + cellBytes*h.hostRoots.made }

// AskOften has a cycle of Go's asked for where one is due for the values the host has been
// given, and is called before it is given one, once for each group at least.
func (h *Heap) AskOften() {
	n := h.spent()
	if n-h.hostRoots.asks.lookedAt < askEvery {
		return
	}
	h.hostRoots.asks.lookedAt = n
	h.sample()
	h.askForValues()
	h.noteLate()
}

// askForValues asks for a cycle of Go's once the values that all hosts of the process have
// been given since the last began to mark have come to the distance.
//
// Where the cycles before have found half of the values dead that there are, or more, the
// heap is collected as well, so that this one frees what they had on Go's heap, and not the
// next. The distance is no less than what lives here: a large heap is marked for that once
// in so much. One that marks in steps has a mark opened, which the cycle does not wait for.
func (h *Heap) askForValues() {
	t := &h.hostRoots
	if t.made == t.asks.made {
		return
	}
	h.tellValues()
	v := h.values()
	if _, reckon := v.Since(askLeast, askValues, askAgain); !reckon {
		return
	}
	dist, paced := h.valuesDistance()
	if paced {
		v.SetDistance(dist)
	} else {
		v.SetDistance(0)
	}
	v.Ask(dist, func() bool {
		if 2*(t.found-t.foundThen) >= uint64(t.liveCount) && !gopace.Collecting() && h.noGC == 0 {
			t.told = true // as Giving does for what a cycle has found
			h.setDue()
		}
		return h.triggerBackgroundGoGC()
	})
}

// noteLate has the host's call wait as it ends (giveWay) where the cycle asked for is under
// way yet, and what may have been dropped has come to a quarter more than the distance. That
// is so with one CPU alone: Go's collector has a quarter of it, and begins when the host's
// turn on it is over, 10 ms later. The host is given 100,000 values in that time, which that
// cycle takes for alive. What it then finds dead is used again once it is swept, by a
// goroutine that lets the host run after each span. Where there are more CPUs the cycle has
// one of them. In a bubble of synctest's the clock stands while others run.
//
// What may have been dropped is all hosts', since the cycle is late for all. But one waits
// only if it has been given askEvery of values itself since the last ended: not one that is
// given few, for what the others are.
func (h *Heap) noteLate() {
	a := &h.hostRoots.asks
	if a.late || h.cfg.NoWaits || !gopace.Collecting() {
		return
	}
	v := h.values()
	all, distance := v.Held(), v.Distance()
	a.late = distance != 0 && all.Unknown+all.Objects >= max(lateLeast, distance+distance/4) &&
		v.Gave(h.goPace)*cellBytes >= askEvery && runtime.GOMAXPROCS(0) == 1 && !gopace.InBubble()
}

// LateUntil is that the call of the host's under way is over, or as good as, and for that
// one ends with done, which may be nil: it waits no longer for a cycle that is late.
func (h *Heap) LateUntil(done <-chan struct{}) {
	if a := &h.hostRoots.asks; a.late {
		a.until = done
	}
}

// noteOver has the script wait at its next safepoint, or the host's call as it ends, whichever
// is first (MakeWay): the heap has taken memory while the process was over Go's limit, with a
// cycle under way that was asked for. Where the CPUs are taken such a cycle is long in coming,
// as its goroutines wait for one each time, and what the process makes meanwhile goes past the
// limit by as much as it makes. Each time it takes memory it is asked anew, so that the script
// runs between two waits.
//
//go:noinline
func (h *Heap) noteOver() {
	a := &h.hostRoots.asks
	if a.over || h.cfg.NoWaits || gopace.InBubble() {
		return
	}
	a.over, a.late = true, true
	if h.called && h.noGC == 0 && h.OnDue != nil {
		h.OnDue(1)
	}
}

// Over reports whether the script, or the host's call, is to let a cycle of Go's go on
// (MakeWay), since the process is over Go's limit.
func (h *Heap) Over() bool { return h.hostRoots.asks.over }

// MakeWay lets the cycle under way that was asked for have the CPU until it is over or the
// process within Go's limit, for no longer than waitMost, and not once the script is to end,
// which done and abort say. Who waits has the runtime, as while its script runs, and nothing
// else of the engine's.
func (h *Heap) MakeWay(done, abort <-chan struct{}) {
	a := &h.hostRoots.asks
	a.over, a.late, a.until = false, false, nil
	if gopace.StillOver() {
		h.giveWay(gopace.StillOver, done, abort)
	}
}

// giveWay lets the cycle under way that was asked for have the CPU while goesOn says so, for
// no longer than waitMost, and not once until or abort is closed.
// It sleeps: a goroutine that yields has the CPU again at once, where no other waits for it,
// and the collector only what it is due. What the mark has found dropped goes before the
// collection that is made as the call ends, where one is due: that one would mark it all,
// and another be due once it is let go of.
func (h *Heap) giveWay(goesOn func() bool, until, abort <-chan struct{}) {
	start := spanclock.Now()
	tick := time.NewTimer(0)
	defer tick.Stop()
	cycles := gopace.Cycles()
	for goesOn() {
		left := waitMost - time.Duration(spanclock.Now()-start)
		if left <= 0 {
			break
		}
		tick.Reset(min(left, 200*time.Microsecond))
		select {
		case <-tick.C:
			continue
		case <-until:
		case <-abort:
		}
		break
	}
	if gopace.Cycles() != cycles {
		h.hostRoots.lookedAt = math.MaxUint64 // the next look does not wait for the cycle to be told of
	}
	took := uint64(spanclock.Now() - start)
	h.stats.GaveWay++
	h.stats.GaveWayFor += took
	h.stats.GaveWayMost = max(h.stats.GaveWayMost, took)
}

// markHostRoots visits the host's values for a major collection, but for the youngest
// while they are to wait (markYoung).
func (h *Heap) markHostRoots(v *Visitor) {
	if !h.youngWait {
		h.traceHostRoots(v)
		return
	}
	t := &h.hostRoots
	older := 0
	for c := range t.chunks {
		slots := t.chunks[c].slots
		for i := range slots {
			if s := &slots[i]; s.inUse && !t.isYoung(s) {
				v.VisitValue(s.val)
				older++
			}
		}
	}
	h.steps.older = max(h.steps.older, older)
}

// traceHostRoots visits the host's values: a minor collection's those alone that were given
// since the last. What that one visited is old, as a slot's value is never another until the
// slot is given anew, which has another number then. One that was broken out of its group
// since has one too, and is visited once more.
func (h *Heap) traceHostRoots(v *Visitor) {
	t := &h.hostRoots
	visited := uint64(0)
	if v.PassesSeen() {
		visited = t.visited
	}
	if !v.isMajor && v.Sweeps() {
		t.visited = t.made
	}
	for c := range t.chunks {
		if t.chunks[c].given <= visited {
			continue
		}
		slots := t.chunks[c].slots
		for i := range slots {
			// How long ago it was given is told by the low 32 bits: one that has been there
			// for longer than those go may be visited again.
			if s := &slots[i]; s.inUse && uint64(uint32(t.made)-s.no) <= t.made-visited {
				v.VisitValue(s.val)
			}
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
	for c := range h.hostRoots.chunks {
		slots := h.hostRoots.chunks[c].slots
		for i := range slots {
			if s := &slots[i]; s.inUse {
				fn(s.val)
			}
		}
	}
	h.scopes.each(fn)
}

// RootState is what the table of the host's values has of one slot, for a test to print of
// a value that was dropped and is there still.
type RootState struct {
	Slot, Gen     uint32
	InUse         bool
	Group, Groups int // its group's place among the groups, and the halves behind them, or -1 if it is in none (breakUp)
	Cells, Used   int // how many cells that was given, and how many of their slots are in use
	Left          int // of the groups before this one some are to be broken up
	Slots         int // how many slots are in use, all told
}

// RootStateForTest is the state of the slot idx. It reads no weak pointer, which would
// keep what it names while Go marks.
func RootStateForTest(h *Heap, idx uint32) RootState {
	t := &h.hostRoots
	st := RootState{Slot: idx, Group: -1, Groups: len(t.groups.list) + len(t.groups.halves.list), Left: t.groups.left, Slots: t.liveCount}
	s := t.at(idx)
	if s == nil {
		return st
	}
	st.Gen, st.InUse = s.gen, s.inUse
	for i := range st.Groups {
		list, at := t.groups.list, i
		if at >= len(list) {
			list, at = t.groups.halves.list, at-len(list)
		}
		e, has, used := &list[at], false, 0
		for j := range e.n {
			if s := t.slotOf(e, j); s != nil {
				used++
				has = has || e.slots[j] == idx
			}
		}
		if has {
			st.Group, st.Cells, st.Used = i, int(e.n), used
		}
	}
	return st
}

// RootSlotForTest is the slot that cell names.
func RootSlotForTest(cell *RootCell) uint32 { return cell.slot }

// LookInMarkForTest is how many cycles are to be counted for a look while Go marks (Looks).
func LookInMarkForTest(h *Heap) uint64 { return h.hostRoots.when.at }

// OlderForTest is how many of h's values are older ones: what Go's collector has told of them
// is known (isYoung).
func OlderForTest(h *Heap) (n int) {
	for c := range h.hostRoots.chunks {
		for i := range h.hostRoots.chunks[c].slots {
			if s := &h.hostRoots.chunks[c].slots[i]; s.inUse && !h.hostRoots.isYoung(s) {
				n++
			}
		}
	}
	return n
}

// LateForTest has the cycle that was asked for be late (noteLate).
func LateForTest(h *Heap) { h.hostRoots.asks.late = true }

// OverForTest has the host's call wait as it ends, as when the process is over Go's limit
// (noteOver).
func OverForTest(h *Heap) { h.hostRoots.asks.over, h.hostRoots.asks.late = true, true }
