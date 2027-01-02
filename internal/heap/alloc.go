package heap

import (
	"math"
	"math/bits"
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// Config configures a Heap instance (per-runtime, never package globals).
type Config struct {
	// MinorTrigger is the allocation bytes between minor collections (default 4 MiB).
	MinorTrigger uint64
	// MajorMinBytes is the minimum bytes-in-use before a growth-triggered major GC (default 4 MiB).
	MajorMinBytes uint64
	// FreshBlocks has small objects made in empty blocks alone, not in the
	// holes a collection leaves in others (SetFreshBlocks).
	FreshBlocks bool
	// NoStackScan has no collection read the goroutine's stack, as where the
	// check of how Go lays it out has failed (ScansStack).
	NoStackScan bool
	// NoWaits has the host never wait for Go's collector (CatchUp).
	NoWaits bool
	// Steps has major collections mark in steps between the minor ones
	// (stepMark).
	Steps StepMode
	// Ahead is how large heaps are marked (drainSome).
	Ahead AheadMode
	// Records and Externs are how many records of each table and external
	// payloads the heap has room for from the start: what its host makes at
	// once, which the tables would else be copied some ten times to hold.
	Records [numRecordTables]int
	Externs int
	// Checks are the collector's checks (gc_checks.go).
	Checks
	// Hooks allows tests to inject OS reservation/release behavior.
	Hooks *ReserveHooks
	// GoGC overrides runtime.GC() for deterministic dropped-host-value tests.
	GoGC func()
	// GoDropped stands for Go's pace in a test of what it is told has died on
	// Go's heap (tellFreed).
	GoDropped func(n uint64)
	// Values stands for the process's sum of what hosts have been given (gopace.AllValues)
	// in a test that asks when a cycle is due for them.
	Values *gopace.Values
}

// MemoryStats reports disjoint memory categories.
type MemoryStats struct {
	LastMajorLiveBytes    uint64
	OccupiedLineBytes     uint64
	SmallAllocatedSinceGC uint64
	LargeObjectBytes      uint64
	CommittedHeapBytes    uint64
	ReservedAddressBytes  uint64
	GoExternalBytes       uint64
	RecordBytes           uint64 // Go's bytes that records keep (RecordGrew)
	RecordSideBytes       uint64 // and those they keep besides (RecordKept)
	CollectorListBytes    uint64 // Go's bytes that are the collector's own lists and maps
	CollectorMetaBytes    uint64 // those, and the table of the payloads
	MinorGCs              uint64
	MajorGCs              uint64
	GapMajors             uint64 // major collections after which gaps are filled (fillGaps)
	GivenBack             uint64 // how often memory was given back after one (CollectAll, CollectIdle, Polled)
	HostRootGoGCs         uint64
	HostRootsGiven        uint64 // how many values the host was given, all told
	CatchUps              uint64 // how often the host waited for a cycle of Go's (waitForGo)
	WaitedMost            uint64 // the longest of those waits, in nanoseconds
	GaveWay               uint64 // how often the host let a cycle of Go's mark as its call ended (giveWay),
	GaveWayFor            uint64 // for how long, all told, in nanoseconds,
	GaveWayMost           uint64 // and the longest
	MinorSurvivorBytes    uint64
	LastMajorLiveCount    uint64
	CardsScanned          uint64
}

type losEntry struct {
	ref      Ref
	hold     memHold
	allocSz  uint64 // object's allocSize
	spanSize uint64 // OS page-aligned span size
}

// Heap is one runtime's StickyImmix engine heap and collector.
type Heap struct {
	cfg  Config
	cage *cage

	// Fast-path bump allocator state (cursor <= limit <= blockEnd).
	cursor            uintptr
	limit             uintptr
	blockEnd          uintptr
	cursorAtReconcile uintptr
	curBlock          *blockMeta

	// Medium-object overflow bump state (256 B .. 8,192 B).
	ovCursor   uintptr
	ovBlockEnd uintptr
	ovBlock    *blockMeta

	// Block lists.
	freeBlocks        []*blockMeta
	recyclableBlocks  []*blockMeta
	holes             []hole // those of curBlock not yet allocated in
	gapped            bool   // blocks are filled in the gaps between their objects
	gaps              []hole // gapsOf's last
	fullBlocks        []*blockMeta
	usedSinceGCBlocks []*blockMeta
	taken             []bool // by block, whether it is one of those (takeBlock)
	nextBlockIdx      uint32
	openChunk         *cageChunk // the chunk whose blocks are not all made (unmadeBlocks)

	// Large Object Space (young and old lists).
	youngLOS []*losEntry
	oldLOS   []*losEntry

	// External Go-owned payloads.
	externs      externTable
	youngExterns []youngExtern
	// replacedExterns are the young owners that were given another payload in
	// place of the one youngExterns knows the pages of.
	replacedExterns []Ref
	oldExterns      []Ref

	// Collector state.
	totalAllocated uint64
	minorTrigger   uint64
	liveColor      uint8 // ColorOldA or ColorOldB
	alsoLive       uint8 // liveColor, but between the steps of an open mark the color of what it reached (stepMark)
	lineMark       uint8 // what a line is marked with: lineReached too in a step
	steps          stepMark
	looking        bool // a look ahead asks a record (recordLook)
	remSet         []Ref
	loose          []Ref // VisitLoose's, not visited yet
	worklist       []Ref
	ephemerons     []Ref

	// Value stacks, HandleScope stacks, and HostRoots.
	stacks          []*ValueStack
	handleVals      []Value
	handleValHigh   int
	handlesSeen     int // how many of handleVals the last collection visited
	handleAtoms     []uint32
	handleAtomHigh  int
	hostRoots       hostRootTable
	scopes          scopeTable
	hostRootGoGCs   atomic.Uint64
	bgGoGCDone      atomic.Bool
	waits           atomic.Bool // something may wait for a safepoint (Waits)
	goPace          *gopace.Heap
	nearLimit       bool    // the process's memory is near the limit the host set for Go's
	externAllocated uint64  // payloads' and records' bytes, ever (externGrew)
	recordBytes     uint64  // Go's bytes that records keep (RecordGrew)
	recordSide      uint64  // Go's bytes that records keep besides (RecordKept)
	lastMajorOwn    uint64  // ownBytes after the last major collection (noteLeft)
	lastMajorOnGo   uint64  // onGo's then
	lookedOnGo      uint64  // onGo's when it last asked for a look at Go's figures, or the least since
	keptOf          float32 // of what the heap grew by before that one, what lived over what died, 1 at most (noteDied)
	goRest          uint64  // what the last of Go's cycles AfterGoCycle was told of found live that onGo does not count
	hostCycles      uint64  // how many the host had had Go run as AfterGoCycle was last called (gopace.HostCycles)
	passedBy        bool    // one has passed since the last major collection that this heap, small and changed since, was not collected for
	goRestLow       uint64  // the least one has since the last major collection, 0 before the first
	countedBefore   uint64  // onGo as major collections began since AfterGoCycle was last told of a cycle, the most, 0 where none has
	youngWait       bool    // the mark is to come to the host's youngest values last (markYoung)
	exhausted       bool    // an allocation found no memory (spaceSpent, tooLong)
	maxElems        uint32  // the most values a storage holds (MaxElems)

	// Record tables (shapes, templates, realms, modules, compiled code).
	records           [numRecordTables]recordTableState
	recordsFrom       uint // the numbers of a table past it are its last (recordsShort)
	touchedRecords    []recordRef
	deadRecords       []recordRef // sweepRecordsMajor's, empty between two
	recordWorklist    []recordRef
	recordMarkGen     uint32
	recordMajorActive bool
	verifyRecordSeen  map[recordRef]bool
	verified          verified
	verifyRecordWork  []recordRef

	// TracedRefs (e.g. WebAssembly references) and registered weak sweepers.
	tracedRefs   tracedRefTable
	weakSweepers []func(isMajor bool, isLive func(Ref) bool)

	// What has been allocated, and what is due for it.
	lastMajorInUse     uint64
	majorEnd           time.Time     // when the last major collection ended
	majorTook          time.Duration // how long it took
	turnTime           time.Duration // what is left for collections as turns end (TurnEnded)
	turnCost           float64       // about what a major collection takes, ns for each byte it leaves
	turnLook           time.Time     // when turnTime was last reckoned
	turnNext           uint32        // which of turns next looks whether one is due
	majorInTurn        bool          // the last major collection was none of those
	turnMajor          bool          // the major collection that is due is one of those
	quiet              time.Duration // how long after majorEnd the heap is collected in any case (Polled)
	quietDue           bool          // majorDue is set for that
	turns              uint32        // Polled's
	givingBack         bool          // the major collection under way keeps nothing for what is allocated next (CollectAll)
	losTaken           uint64        // the memory of the large objects allocated since losWarm was set
	losWarm            uint64        // what a major collection found worth keeping committed (warmLOS)
	losBefore          uint64        // what was allocated of them before the last major collection
	late               lateBack      // what the last step of a mark left to the minor collections after it to give back
	lateRecords        lateRecords   // what the dead records of that step still have on Go's heap
	losWarmAt          uint64        // totalAllocated then
	lastMajorLiveBytes uint64
	occupiedLineBytes  uint64
	smallAllocSinceGC  uint64
	allocSinceMinor    uint64 // small + LOS + external bytes, those of Go's heap twice, since last GC (trigger)
	largeObjectBytes   uint64
	gcDue              bool
	majorDue           bool
	markDue            bool // RequestMark asked
	noGCReconcile      bool
	noGC               int
	ended              bool // EndCollections: no collection runs
	busy               bool // true during allocator/GC mutations (panic safety)
	closed             bool
	shut               uint8 // nobody has the runtime, and no one may allocate: shutIdle or shutAlone (Shut)

	// OnTracedSweep, in a heap that poisons what dies (Checks), is called
	// before a major collection frees the TracedRefs its walk did not come
	// to, with a func that tells whether one stays: a check of the walk.
	OnTracedSweep func(stays func(TracedRef) bool)

	// Root & tracing callbacks provided by the VM/embedder (or replay harness).
	TraceRoots    func(v *Visitor)
	TraceLast     func(v *Visitor, mark func())                                            // in a major collection, once all that is reached is marked: visits what is kept besides, and calls mark, which marks what that reaches
	LookAhead     func(v *Visitor, mark func())                                            // before a look ahead (lookAhead): visits what TraceLast would, as far as that is known
	LookPart      func(v *Visitor, first bool) (more bool)                                 // a part of a look ahead that is the runtime's own (Ask), called until there is no more
	TraceFilled   func(v *Visitor)                                                         // in the last step of a mark in steps: visits what the runtime was told of as its caches took it
	SweepFilled   func(isLive func(Ref) bool, isRecordLive func(RecordTable, uint32) bool) // before the records' sweep in a major collection: lets go in the same of what died
	TraceWeak     func(isMajor bool, isLive func(Ref) bool)
	TraceCustom   func(ref Ref, kind Kind, v *Visitor)
	TraceAtoms    func(v *Visitor) // visits every atom there is
	HoldAtoms     func(done bool)  // puts the atoms' marks by, or, where done, fails for one marked since that was not before, and puts them back (checkSteps)
	CustomSize    func(ref Ref, kind Kind) uint64
	OnMajorStart  func()
	OnBeforeMinor func() // optional check right before a minor GC
	OnVisitAtom   func(v *Visitor, id uint32)
	KeepsAtom     func(id uint32) bool // whether the atom id is never freed (Checks.Remembered)
	OnVisitRecord func(table RecordTable, id uint32)
	OnMinorVerify func(missing []Ref) // optional test hook
	mistold       func(owner Ref) Ref // MisTell's
	minorsAsked   int                 // the minor collections begun under Checks.Remembered
	named         *namedAt            // what the last collection left named (Checks.Remembered)
	// OnVisitedWhole tells the check of what is remembered (Checks) which
	// records and which payloads every minor collection visits, remembered or
	// not.
	OnVisitedWhole   func(record func(table RecordTable, id uint32), payload func(p Payload))
	OnRememberedScan func(owner Ref)             // optional test hook for scan counts
	InFrame          func() bool                 // whether a frame runs or a call of Go's is made, whose Go code may hold references in variables
	StackAtom        func(v *Visitor, id uint32) // visits id, a word of the goroutine's stack, if it is an atom
	goStack          goStack                     // the scans of the goroutine's stack (gostack.go)
	spans            spanSet                     // where the objects lie, while dead ones are poisoned or the stack is scanned
	stressed         int                         // the collections Checks.Stress made
	stressSteps      int                         // safepoint steps seen since the last Checks.Stress collection
	asked            int                         // the calls of Due under Checks.Stress
	OnDue            func(within int)            // brings the runtime's next Safepoint about, a collection being due, within so many back edges, and calls
	OnOverdue        func(since uint64)          // in a heap that poisons, told by an allocation that a collection has been due since an earlier one, and none made for since bytes
	OnAfterMinor     func(MemoryStats)           // optional observer right after a minor GC
	OnAfterMajor     func(MemoryStats)           // optional observer right after a major GC
	OnExhausted      func()                      // an allocation found no memory at all (spaceSpent), or asked for what no storage holds (tooLong): need not return

	// Cumulative statistics.
	stats MemoryStats

	// Last, for no other field to move.

	// NamesTold, in a heap that poisons, asks both of all that rec names by what was
	// on a list of the runtime's for the last step of a mark in steps (checkNames);
	// with a nil rec the check is over.
	NamesTold func(rec Record, isLive func(Ref) bool, isRecordLive func(RecordTable, uint32) bool)
	noted     *notedNames // what a look ahead found, in a heap that poisons (checkNames)
	// NamedWhere, in such a heap, says for checkNames which part of rec names what is
	// or isRecord says yes to.
	NamedWhere func(rec Record, is func(Ref) bool, isRecord func(RecordTable, uint32) bool) string

	// OwnLayout, if set, reports whether a layout, by its number, is one object's own,
	// so that VerifyHeap is to find it with one alone.
	OwnLayout func(layout uint32) bool

	ahead    ahead    // how a large heap is marked (drainSome)
	aheadFor *Visitor // drainAhead's

	// givenBack is what had been allocated as memory was last given back
	// (giveBack), and what the heap kept on Go's then (SinceGivenBack). The
	// heap wants to be collected, once its runtime is left alone, from where it
	// has allocated idleAt on, and says so once (IdleWanted).
	givenBack  struct{ made, onGo uint64 }
	idleAt     uint64
	idleWanted bool
	GoMarks    func() bool // whether Go's collector marks now, if it can be known
	called     bool        // a call of the host's has begun (CalledSince)

	profiles []*Profile // those under way, nil for none
	// payloadsAt is what the bytes allocated since the last collection are
	// compared with where an object gets a payload: minorTrigger, as a
	// collection is due then, or, while there are profiles, 0, so that each
	// payload is told of (payloadMade).
	payloadsAt uint64
	// asksFrom is how large a piece of Go's memory is asked for before it is made (MakeForGo).
	asksFrom uint64

	waiting waiting
}

// New creates a new StickyImmix Heap with its virtual-memory cage.
func New(cfg Config) (*Heap, error) {
	if n := cfg.Steps.Nursery; n != 0 && cfg.MinorTrigger == 0 {
		cfg.MinorTrigger = uint64(n) << 10
	}
	if cfg.MinorTrigger == 0 {
		cfg.MinorTrigger = 4 << 20
	}
	if cfg.MajorMinBytes == 0 {
		cfg.MajorMinBytes = 4 << 20
	}

	c, err := newCage(cfg.Hooks)
	if err != nil {
		return nil, err
	}
	// No heap is without its cage: the layout lock's pads are kept in the
	// binary, never called (internal/cmd/layoutpad's keptBy).
	if c == nil {
		layoutPadXH()
		layoutPadXO()
		layoutPadXP()
	}
	h := &Heap{
		cfg:          cfg,
		maxElems:     MaxValueArrayCap,
		cage:         c,
		externs:      newExternTable(cfg.Externs),
		youngExterns: make([]youngExtern, 0, cfg.Externs),
		hostRoots:    newHostRootTable(),
		tracedRefs:   newTracedRefTable(),
		minorTrigger: cfg.MinorTrigger,
		idleAt:       idleLeast,
		idleWanted:   true,
		payloadsAt:   cfg.MinorTrigger,
		asksFrom:     asksFrom(cfg.Hooks),
		majorEnd:     time.Now(),
		turnTime:     turnFirst,
		turnLook:     time.Now(),
		quiet:        quietFirst,
		liveColor:    ColorOldA,
		alsoLive:     ColorOldA,
		lineMark:     1,
		goPace:       gopace.NewHeap(),
		hostCycles:   gopace.HostCycles(),
		remSet:       make([]Ref, 0, 1024),
	}
	c.owner.setPace(h.goPace)
	c.collects = &h.busy
	if is64Bit == 0 {
		c.forChunk = h.roomForChunk
	}
	if cfg.Fences || fencesDefault {
		c.startFences(h)
	}
	for i := range h.records {
		h.records[i] = newRecordTableState(cfg.Records[i])
	}
	h.recordsFrom = lastRecord - recordReserve
	if cfg.Hooks != nil && cfg.Hooks.MaxRecords != 0 {
		h.recordsFrom = uint(cfg.Hooks.MaxRecords) - recordReserve
	}
	// NoLayout's, which is in use by no record and given to none.
	h.records[RecordShape].slots = append(h.records[RecordShape].slots, recordSlot{})
	h.goStack.on = !cfg.NoStackScan && goStackError() == nil
	h.gapped = cfg.Gaps && h.goStack.on
	h.spans.whole = h.lists()
	h.Waited()
	return h, nil
}

// Close gives up the heap's memory (idempotent): to the system, or, a small
// heap's, to the heaps made next (keptCages).
func (h *Heap) Close() {
	if h == nil || h.closed {
		return
	}
	// The last values are Go's to free, as those before; what was allocated with them goes here.
	h.hostRoots.asks.allocated = h.madeAll()
	h.tellValues()
	h.closed = true
	h.steps.on = false // no mark is open of what is given up
	h.profiles = nil
	h.goPace.Close()
	// A host may keep the closed runtime, and h with it: what Go has of its values and its
	// objects is let go of as a whole.
	h.hostRoots.letGo()
	h.externs.letGo()
	for _, s := range h.stacks {
		s.mem, s.basePtr = nil, nil
	}
	if !h.cutShort() && h.cfg.Checks == (Checks{}) && h.cage.keep() {
		h.cage.forget()
		h.cage = &cage{} // another heap's from here on
		return
	}
	set := h.cage.owner.set
	h.cage.close() // forgets once no other goroutine gives warm memory back
	if is64Bit == 0 {
		set.sys.Await(closeMost, liveRuntimes.Load() == 0)
	}
}

// closeMost is how long a Close may wait, where addresses have 32 bits, for the cycle of Go's
// that gives back those of the many runtimes closed before it.
const closeMost = 100 * time.Millisecond

// KeepAlive keeps the heap's mappingOwner alive through the caller's last mapped access.
func (h *Heap) KeepAlive() { runtime.KeepAlive(h.cage.owner) }

// cutShort reports whether a panic, or its goroutine's end, cut short what the heap or its
// runtime was doing. What the heap says of itself, and of the memory it has used, is not to
// be relied on then, and nobody has the cage after it.
func (h *Heap) cutShort() bool { return h.busy || h.ended }

// Broken reports whether a panic or abnormal exit left the heap mid-mutation.
func (h *Heap) Broken() bool { return h.busy }

// Closed reports whether Close has released the heap's OS mappings.
func (h *Heap) Closed() bool { return h.closed }

// EnterNoGC enters a bounded critical section where collection is deferred.
func (h *Heap) EnterNoGC() { h.noGC++ }

// LeaveNoGC leaves a bounded critical section and reconciles the bump limit
// when a trigger was deferred while noGC > 0.
func (h *Heap) LeaveNoGC() {
	if h.noGC > 0 {
		h.noGC--
		if h.noGC == 0 && h.noGCReconcile {
			h.leaveNoGCReconcile()
		}
	}
}

//go:noinline
func (h *Heap) leaveNoGCReconcile() {
	h.noGCReconcile = false
	h.reconcileLimit()
	if h.wants() {
		h.askNow()
	} else if h.cfg.Stress != 0 {
		h.askStress()
	}
}

// setDue has the runtime collect at its next safepoint: OnDue, where the
// runtime may collect now, brings that safepoint about. Every slow
// allocation made meanwhile asks again, so that a safepoint passed where the
// runtime could not collect costs only the bytes up to the next.
func (h *Heap) setDue() {
	if h.gcDue && h.cfg.Poison && h.noGC == 0 && h.OnOverdue != nil {
		h.OnOverdue(h.allocSinceMinor)
	}
	h.askNow()
}

func (h *Heap) askNow() {
	h.gcDue = true
	h.wait()
	if h.noGC > 0 {
		h.noGCReconcile = true
	} else if h.OnDue != nil {
		h.OnDue(h.dueIn())
	}
}

// askStress asks the runtime for the next Checks.Stress safepoint within the
// remaining dueIn budget.
func (h *Heap) askStress() {
	h.askStressIn(max(h.dueIn()-h.stressSteps, 1))
}

func (h *Heap) askStressIn(within int) {
	if h.noGC > 0 {
		h.noGCReconcile = true
	} else if h.OnDue != nil {
		h.OnDue(within)
	}
}

// NoGC returns the current collection-deferral depth.
func (h *Heap) NoGC() int { return h.noGC }

// Header returns the 8-byte common header of object ref.
//
//go:nosplit
func (h *Heap) Header(ref Ref) *Header {
	return (*Header)(h.cage.ptrAt(ref))
}

// Ptr returns the unsafe.Pointer to ref inside mapped storage.
//
//go:nosplit
func (h *Heap) Ptr(ref Ref) unsafe.Pointer {
	return h.cage.ptrAt(ref)
}

// Addr returns the raw uintptr address of ref.
func (h *Heap) Addr(ref Ref) uintptr { return h.cage.addrOf(ref) }

// Base returns the cage base address (0 on 32-bit targets).
func (h *Heap) Base() uintptr { return h.cage.baseAddr }

// BumpPtrs returns pointers to the fast-path Immix bump cursor and limit.
func (h *Heap) BumpPtrs() (cursor, limit *uintptr) { return &h.cursor, &h.limit }

// RefOf converts a raw address inside mapped storage back to a Ref.
func (h *Heap) RefOf(addr uintptr) Ref { return h.cage.refOf(addr) }

// ValueArrayHeader returns the 16-byte header of a ValueArray / PropStore / EphemeronTable.
func (h *Heap) ValueArrayHeader(ref Ref) *ValueArrayHeader {
	return (*ValueArrayHeader)(h.cage.ptrAt(ref))
}

// ValueArraySlotPtr returns a pointer to slot idx of a ValueArray.
func (h *Heap) ValueArraySlotPtr(ref Ref, idx uint32) *Value {
	return (*Value)(unsafe.Add(h.cage.ptrAt(ref), uintptr(ValueArrayHdrSize)+uintptr(idx)*ValueSize))
}

// ObjectHeader returns the 16-byte ObjectHeader of ref.
func (h *Heap) ObjectHeader(ref Ref) *ObjectHeader {
	return (*ObjectHeader)(h.cage.ptrAt(ref))
}

// ArrayHeader returns the 32-byte ArrayHeader of ref.
func (h *Heap) ArrayHeader(ref Ref) *ArrayHeader {
	return (*ArrayHeader)(h.cage.ptrAt(ref))
}

// ExoticHeader returns the 32-byte ExoticHeader of ref.
func (h *Heap) ExoticHeader(ref Ref) *ExoticHeader {
	return (*ExoticHeader)(h.cage.ptrAt(ref))
}

// FunctionHeader returns the 48-byte FunctionHeader of ref.
func (h *Heap) FunctionHeader(ref Ref) *FunctionHeader {
	return (*FunctionHeader)(h.cage.ptrAt(ref))
}

// CellHeader returns the 16-byte CellHeader of ref.
func (h *Heap) CellHeader(ref Ref) *CellHeader {
	return (*CellHeader)(h.cage.ptrAt(ref))
}

// RawArrayHeader returns the 16-byte RawArrayHeader of ref.
func (h *Heap) RawArrayHeader(ref Ref) *RawArrayHeader {
	return (*RawArrayHeader)(h.cage.ptrAt(ref))
}

// reconcileConsumed accounts for bump bytes consumed since the last reconcile.
func (h *Heap) reconcileConsumed() {
	if h.cursor > h.cursorAtReconcile {
		delta := uint64(h.cursor - h.cursorAtReconcile)
		h.noteSpan(h.cursorAtReconcile, h.cursor)
		h.totalAllocated += delta
		h.smallAllocSinceGC += delta
		h.allocSinceMinor += delta
		if h.profiles != nil {
			h.profileConsumed(delta)
		}
		h.cursorAtReconcile = h.cursor
	}
	h.noteMade()
}

// reconcileLimit sets h.limit from what bounds the bump: the end of the block's
// room, what is left to allocate before the next minor collection, and the next
// sample of a profile.
func (h *Heap) reconcileLimit() {
	h.reconcileConsumed()
	h.payloadsAt = h.minorTrigger
	if h.profiles != nil {
		h.payloadsAt = 0
	}
	if h.curBlock == nil || h.cursor >= h.blockEnd {
		h.limit = h.cursor
		return
	}
	avail := uint64(h.blockEnd - h.cursor)
	if h.noGC > 0 {
		h.noGCReconcile = true
	}
	if h.noGC == 0 && !h.gcDue && h.minorTrigger > 0 {
		var remTrigger uint64
		if trigger := h.trigger(); h.allocSinceMinor < trigger {
			remTrigger = trigger - h.allocSinceMinor
		}
		if remTrigger < avail {
			avail = remTrigger
		}
	}
	if h.profiles != nil {
		avail = h.profileRoom(avail)
	}
	h.limit = h.cursor + uintptr(avail)
}

// AllocDynamic allocates alignedSize bytes in the appropriate space:
// sizes > MaxImmixObjSize (8,192 B) always go to LOS before any bump check.
func (h *Heap) AllocDynamic(size uint64, kind Kind) (Ref, error) {
	aligned := alignUp64(size, 8)
	if aligned < HeaderSize {
		aligned = HeaderSize
	}
	if aligned > MaxImmixObjSize {
		return h.allocLOS(aligned, kind, true)
	}
	return h.AllocImmix(aligned, kind)
}

// allocDynamicNoZero is AllocDynamic for callers that initialize every byte
// they expose (ValueArray with InitLen=0 and cleared cards, or flat strings
// whose bytes are written before publication), skipping the warm-LOS clear. A
// large object then holds anything, as one in a block does.
func (h *Heap) allocDynamicNoZero(size uint64, kind Kind) (Ref, error) {
	aligned := alignUp64(size, 8)
	if aligned < HeaderSize {
		aligned = HeaderSize
	}
	if aligned > MaxImmixObjSize {
		return h.allocLOS(aligned, kind, false)
	}
	return h.AllocImmix(aligned, kind)
}

// alignLong is before a flat string or a raw array of size bytes is allocated at
// the cursor: padLong. A short one, as most are, is told apart in the caller.
func (h *Heap) alignLong(size uint64, kind Kind) {
	if size >= longAligned {
		h.padCursor(size, kind)
	}
}

// padCursor is alignLong's for an object of longAligned bytes and more: it lays
// padLong's gap at the cursor.
func (h *Heap) padCursor(size uint64, kind Kind) {
	if size <= MaxImmixObjSize {
		if pad := padLong(size, kind, h.cursor, h.limit); pad != 0 {
			// Zeros are gone past where the objects are found one after another
			// (eachObject).
			clear(unsafe.Slice((*uint64)(h.cage.ptrAt(h.cage.refOf(h.cursor))), pad/8))
			h.cursor += pad
		}
	}
}

// padLong is how far past at an object of size bytes begins, which has room as far
// as end. The bytes of a flat string or a raw array that is long enough to be
// gone through by the processor's widest loads begin a cache line, where there is
// room: at another word one load of 32 bytes in two lies across two lines,
// and costs twice, for as long as the object lives.
func padLong(size uint64, kind Kind, at, end uintptr) uintptr {
	data := uintptr(RawArrayHdrSize) // and StringHdrSize
	switch kind {
	case KindFlatUTF8String:
		data = FlatUTF8DataOffset
	case KindFlatASCIIString, KindRawArray:
	default:
		return 0
	}
	pad := -(at + data) & 63
	if size < longAligned || pad > end-at || uintptr(size) > end-at-pad {
		return 0
	}
	return pad
}

// longAligned is the size from which padLong aligns: the 28 bytes that takes on
// average are a twentieth of it.
const longAligned = 512

var _ [RawArrayHdrSize]byte = [StringHdrSize]byte{}

// AllocImmix allocates an Immix-eligible object (size <= MaxImmixObjSize).
func (h *Heap) AllocImmix(size uint64, kind Kind) (Ref, error) {
	aligned := alignUp64(size, 8)
	if aligned > MaxImmixObjSize {
		return RefNull, ErrMemoryLimit
	}
	if uintptr(aligned) <= h.limit-h.cursor {
		ptr := h.cursor
		h.cursor += uintptr(aligned)
		ref := h.cage.refOf(ptr)
		h.initHeader(ref, kind, ColorYoung|FlagLogged)
		return ref, nil
	}
	return h.slowAlloc(aligned, kind)
}

func (h *Heap) initHeader(ref Ref, kind Kind, flags uint8) {
	hdr := h.Header(ref)
	hdr.Kind = kind
	hdr.Flags = flags
	hdr.Aux16 = 0
	hdr.Aux32 = 0
}

// Shut has every allocation until Open fail, where the runtime's heaps are checked for
// it: the host has left the runtime, and from here on a collection on another goroutine
// may change what an allocation changes. No room is left to the bump, so that the first
// allocation comes to askIfDue, and the check costs the others nothing. idle says that
// such collections are made of it: none is then to be asked for either, nor what they go
// by to be changed (askTaken).
func (h *Heap) Shut(idle bool) {
	h.shut, h.limit = shutAlone, h.cursor
	if idle {
		h.shut = shutIdle
	}
}

// What Heap.shut is where it is not open.
const (
	shutIdle  = 1 + iota // another goroutine may collect
	shutAlone            // none does, as a test has it
)

// askTaken panics where nobody has the runtime and another goroutine may be collecting it.
func (h *Heap) askTaken() {
	if h.shut == shutIdle {
		panic(errTaken)
	}
}

const errTaken = "heap: a collection, or a change of what it goes by, in a runtime that nobody has: it may be collected on another goroutine just then (vm.Runtime's EnterEntry and BeginUse take it)"

// Open is Shut's end. The next allocation finds the bump's room again.
func (h *Heap) Open() { h.shut = 0 }

const errShut = "heap: an allocation in a runtime that nobody has: between two calls of the host's it may be collected on another goroutine (vm.Runtime's EnterEntry and BeginUse take it)"

// askIfDue asks for a collection if one is due with need bytes more. An
// allocation never collects: what Go holds in locals while it allocates is no
// root, and need not be. The collection comes at the next Safepoint.
func (h *Heap) askIfDue(need uint64) {
	if h.shut != 0 {
		panic(errShut)
	}
	h.reconcileConsumed()

	if h.gcDue || (h.minorTrigger > 0 && h.allocSinceMinor+need >= h.trigger()) {
		h.setDue()
	}
}

// spaceSpent is called where the cage has no room for an allocation, or the
// system gives no more memory, and says whether to try once more.
//
// The code that allocates holds what no root names, and much of it has no
// way to fail. So the cage keeps a reserve, which the first allocation to
// find no room opens: allocations go on into it, and a safepoint is due,
// where the VM collects and, if as much is not free again, ends the script
// with the out-of-memory error. An allocation that finds no room in the
// reserve either is refused: OnExhausted is told, which the VM ends the
// host's call from.
func (h *Heap) spaceSpent() bool {
	h.RequestMajorGC()
	h.setDue()
	if !h.cage.spent && h.cage.reserve > 0 {
		h.cage.spent = true
		return true
	}
	h.exhausted = true
	if h.OnExhausted != nil {
		h.OnExhausted()
	}
	return false
}

// Spent reports whether the heap has come to use its reserve, and no major
// collection has freed as much again.
func (h *Heap) Spent() bool { return h.cage.spent }

// tooLong refuses what no storage holds as spaceSpent does where there is no memory. A
// caller whose script is to be stopped and its runtime to go on asks first (MaxElems).
//
//go:noinline
func (h *Heap) tooLong() error {
	h.exhausted = true
	if h.OnExhausted != nil {
		h.OnExhausted()
	}
	return ErrMemoryLimit
}

// MaxElems is the most values that a storage holds (AllocValueArray), which one that
// grows to a length a script or a host says asks for before it changes anything.
func (h *Heap) MaxElems() uint32 { return h.maxElems }

// Exhausted reports whether an allocation found no memory at all, or was of what no
// storage holds.
func (h *Heap) Exhausted() bool { return h.exhausted }

// Fits reports whether an allocation of n bytes finds room in the cage.
func (h *Heap) Fits(n uint64) bool {
	// Asked for each string a built-in makes: the part no large object nor
	// chunk has reached does, short of a cage that is nearly full.
	c := h.cage
	return is64Bit == 1 && c.chunkNext+c.reserve+n <= c.losFloor || h.fitsStill(n)
}

// fitsStill is Fits where the part between the chunks and the large objects
// does not do.
//
//go:noinline
func (h *Heap) fitsStill(n uint64) bool {
	return h.cage.warmBytes() >= n || h.cage.hasRoom(n)
}

func (h *Heap) slowAlloc(size uint64, kind Kind) (Ref, error) {
	h.askIfDue(size)

	// The limit is short of the hole's end where a collection is due.
	if h.curBlock != nil && uintptr(size) <= h.blockEnd-h.cursor {
		ptr := h.cursor + padLong(size, kind, h.cursor, h.blockEnd)
		h.cursor = ptr + uintptr(size)
		h.cursorAtReconcile = h.cursor
		h.noteSpan(ptr, h.cursor)
		h.totalAllocated += size
		h.smallAllocSinceGC += size
		h.allocSinceMinor += size
		ref := h.cage.refOf(ptr)
		h.initHeader(ref, kind, ColorYoung|FlagLogged)
		if h.profiles != nil {
			h.profileAlloc(ref, size)
		}
		h.reconcileLimit()
		return ref, nil
	}

	// Medium objects (256 B .. 8,192 B) that don't fit the current small hole go
	// into the dedicated overflow block so they don't waste small holes, and
	// while gaps are filled all that are larger than the least.
	if size >= 256 && h.curBlock != nil && h.curBlock.state == blockRecyclable || h.gapped && size > gapMin {
		if ref, ok, err := h.allocFromOverflow(size, kind); ok || err != nil {
			return ref, err
		}
	}

	// Refill bump cursor from next hole in current block, recyclable blocks, or a new block.
	if err := h.refillBump(size); err != nil {
		if h.spaceSpent() {
			err = h.refillBump(size)
			if err != nil {
				h.spaceSpent()
			}
		}
		if err != nil {
			return RefNull, ErrMemoryLimit
		}
	}

	ptr := h.cursor + padLong(size, kind, h.cursor, h.blockEnd)
	h.cursor = ptr + uintptr(size)
	h.cursorAtReconcile = h.cursor
	h.noteSpan(ptr, h.cursor)
	h.totalAllocated += size
	h.smallAllocSinceGC += size
	h.allocSinceMinor += size
	ref := h.cage.refOf(ptr)
	h.initHeader(ref, kind, ColorYoung|FlagLogged)
	if h.profiles != nil {
		h.profileAlloc(ref, size)
	}
	h.reconcileLimit()
	return ref, nil
}

func (h *Heap) allocFromOverflow(size uint64, kind Kind) (Ref, bool, error) {
	if h.ovBlock == nil || uintptr(size) > h.ovBlockEnd-h.ovCursor {
		blk, err := h.acquireFreeBlock()
		if err != nil {
			return RefNull, false, nil // fall back to normal refill / GC path
		}
		if h.ovBlock != nil {
			h.ovBlock.inOverflow = false
			// h.ovBlock is already in usedSinceGCBlocks; it will be classified on sweep.
		}
		blk.inOverflow = true
		h.takeBlock(blk)
		h.ovBlock = blk
		h.ovCursor = blk.baseAddr + BlockHeaderSize
		h.ovBlockEnd = blk.baseAddr + BlockSize
	}
	ptr := h.ovCursor + padLong(size, kind, h.ovCursor, h.ovBlockEnd)
	h.ovCursor = ptr + uintptr(size)
	h.noteSpan(ptr, h.ovCursor)
	h.totalAllocated += size
	h.smallAllocSinceGC += size
	h.allocSinceMinor += size
	ref := h.cage.refOf(ptr)
	h.initHeader(ref, kind, ColorYoung|FlagLogged)
	if h.profiles != nil {
		h.profileAlloc(ref, size)
	}
	h.reconcileLimit()
	return ref, true, nil
}

func (h *Heap) refillBump(need uint64) error {
	// 1. Try next hole in curBlock.
	if h.curBlock != nil {
		for len(h.holes) > 0 {
			hl := h.holes[0]
			h.holes = h.holes[1:]
			if uint64(hl.end-hl.start) >= need {
				h.cursor = hl.start
				h.blockEnd = hl.end
				h.cursorAtReconcile = h.cursor
				return nil
			}
		}
		// Exhausted curBlock (already tracked in usedSinceGCBlocks; classified on sweep).
		h.curBlock = nil
		h.cursor = 0
		h.limit = 0
		h.blockEnd = 0
		h.cursorAtReconcile = 0
	}

	// 2. Try recyclable blocks.
	if !h.cfg.FreshBlocks {
		for looked := 0; len(h.recyclableBlocks) > 0 && looked < gapLooks; {
			n := len(h.recyclableBlocks) - 1
			blk := h.recyclableBlocks[n]
			h.recyclableBlocks[n] = nil
			h.recyclableBlocks = h.recyclableBlocks[:n]
			if h.gapped {
				looked++
			}
			for h.holes = h.holesOf(blk); len(h.holes) > 0; {
				hl := h.holes[0]
				h.holes = h.holes[1:]
				if uint64(hl.end-hl.start) >= need {
					h.takeBlock(blk)
					h.curBlock = blk
					h.cursor = hl.start
					h.blockEnd = hl.end
					h.cursorAtReconcile = h.cursor
					return nil
				}
			}
			// No hole large enough for `need`, untouched since last GC.
			blk.state = blockFull
			h.fullBlocks = append(h.fullBlocks, blk)
		}
	}

	// 3. Acquire a fresh free block.
	blk, err := h.acquireFreeBlock()
	if err != nil {
		return err
	}
	h.takeBlock(blk)
	h.curBlock, h.holes = blk, nil // a collection may have left another's
	h.cursor = blk.baseAddr + BlockHeaderSize
	h.blockEnd = blk.baseAddr + BlockSize
	h.cursorAtReconcile = h.cursor
	return nil
}

func (h *Heap) acquireFreeBlock() (*blockMeta, error) {
	for {
		if n := len(h.freeBlocks); n > 0 {
			blk := h.freeBlocks[n-1]
			h.freeBlocks[n-1] = nil
			h.freeBlocks = h.freeBlocks[:n-1]
			blk.clearLineMarks()
			blk.markedLines = 0
			blk.holes = blk.holes[:0]
			blk.state = blockRecyclable
			blk.chunk.usedBlks++
			h.cage.takeGiven(blk)
			return blk, nil
		}
		if h.unmadeBlocks() > 0 {
			return h.makeBlock(h.openChunk), nil
		}
		ch, err := h.cage.acquireChunk()
		if err != nil && h.cage.unfence(0) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(ch.blocks) < blocksPerChunk {
			h.openChunk = ch
		}
		// A chunk committed again on 64 bits has blocks of its first time.
		for _, blk := range ch.blocks {
			blk.usedSinceGC = false
			blk.inOverflow = false
			blk.state = blockFree
			h.freeBlocks = append(h.freeBlocks, blk)
		}
	}
}

const blocksPerChunk = ChunkSize / BlockSize

// unmadeBlocks is how many blocks of the open chunk nothing has used, which
// have no blockMeta and whose pages, a header's included, nothing has
// touched. No chunk but the open one has any: a new one is taken only once
// it has none, and a chunk given back is the open one again when it is
// committed again.
func (h *Heap) unmadeBlocks() int {
	if ch := h.openChunk; ch != nil && ch.committed {
		return blocksPerChunk - len(ch.blocks)
	}
	return 0
}

// makeBlock takes the next block of ch that nothing has used: its memory is
// as the system gave it, zero, its line marks with it.
func (h *Heap) makeBlock(ch *cageChunk) *blockMeta {
	off := uintptr(len(ch.blocks)) * BlockSize
	blk := &blockMeta{
		chunk:    ch,
		idx:      h.nextBlockIdx,
		baseAddr: ch.base + off,
		state:    blockRecyclable,
	}
	h.nextBlockIdx++
	ch.blocks = append(ch.blocks, blk)
	ch.usedBlks++
	h.tellHeld()
	return blk
}

func (h *Heap) allocLOS(size uint64, kind Kind, zero bool) (Ref, error) {
	h.askIfDue(size)
	ref, mem, err := h.cage.allocLOSSpan(size, zero)
	if err != nil && (h.cage.finishAside() || h.cage.unfence(0)) {
		ref, mem, err = h.cage.allocLOSSpan(size, zero)
	}
	if err != nil && h.spaceSpent() {
		if ref, mem, err = h.cage.allocLOSSpan(size, zero); err != nil {
			h.spaceSpent()
		}
	}
	if err != nil {
		return RefNull, ErrMemoryLimit
	}
	h.tellHeld()
	if !zero && h.poisons() {
		// What the caller does not write is anything, and is to be seen as that.
		poisonRegion(h.cage.ptrAt(ref), uintptr(size))
	}
	h.initHeader(ref, kind, ColorYoung|FlagLogged|FlagLargeObj)
	entry := &losEntry{
		ref:      ref,
		hold:     holdMem(mem),
		allocSz:  size,
		spanSize: uint64(len(mem)),
	}
	h.youngLOS = append(h.youngLOS, entry)
	// LOS increments LargeObjectBytes (and allocSinceMinor for trigger),
	// NEVER SmallAllocatedSinceGC!
	h.totalAllocated += size
	h.largeObjectBytes += size
	h.losTaken += uint64(len(mem))
	h.allocSinceMinor += size
	if h.profiles != nil {
		h.profileAlloc(ref, size)
	}
	h.reconcileLimit()
	if !h.majorDue && h.lookDue() {
		h.RequestMajorGC()
	}
	if h.waitDue(2) {
		h.caughtUp()
	}
	return ref, nil
}

// --- Typed allocators (initializing recycled holes safely) ---

// AllocValueArray allocates a ValueArray, PropStore, or EphemeronTable using
// the single checked 64-bit size calculation. Card table bytes are
// zeroed and initLen starts at 0.
func (h *Heap) AllocValueArray(kind Kind, allocCap uint32) (Ref, error) {
	// Fast path for small uncarded ValueArrays (allocCap <= CardThreshold => <= 4,112 B).
	if allocCap <= CardThreshold {
		sz := uintptr(ValueArrayHdrSize) + uintptr(allocCap)*ValueSize
		if sz <= h.limit-h.cursor {
			addr := h.cursor
			h.cursor = addr + sz
			ref := h.cage.refOf(addr)
			hdr := (*ValueArrayHeader)(h.cage.ptrAt(ref))
			hdr.Kind = kind
			hdr.Flags = ColorYoung | FlagLogged
			hdr.Aux16 = 0
			hdr.Aux32 = 0
			hdr.AllocCap = allocCap
			hdr.InitLen = 0
			return ref, nil
		}
		ref, err := h.slowAlloc(uint64(sz), kind)
		if err != nil {
			return RefNull, err
		}
		hdr := h.ValueArrayHeader(ref)
		hdr.AllocCap = allocCap
		hdr.InitLen = 0
		return ref, nil
	}
	allocSize, carded, ok := ValueArraySize(allocCap)
	if !ok || allocCap > h.maxElems {
		return RefNull, h.tooLong()
	}
	ref, err := h.allocDynamicNoZero(allocSize, kind)
	if err != nil {
		return RefNull, err
	}
	hdr := h.ValueArrayHeader(ref)
	if carded {
		hdr.Flags |= FlagCarded
	}
	hdr.AllocCap = allocCap
	hdr.InitLen = 0
	if carded {
		h.clearCards(ref, allocCap)
	}
	return ref, nil
}

// allocRawArray is AllocRawArray for a caller that writes every byte: what
// the array holds until then is anything.
func (h *Heap) allocRawArray(byteCap uint32) (Ref, error) {
	allocSize, ok := RawArraySize(byteCap)
	if !ok {
		return RefNull, h.tooLong()
	}
	h.alignLong(allocSize, KindRawArray)
	ref, err := h.AllocDynamic(allocSize, KindRawArray)
	if err != nil {
		return RefNull, err
	}
	hdr := h.RawArrayHeader(ref)
	hdr.ByteCap = byteCap
	hdr.ByteLen = byteCap
	return ref, nil
}

// ObjectInRoom is AllocObjectWithFlags for an object with no slots of its own, where it has
// room beside the last one made: it asks for no collection and no memory, and so returns
// RefNull where there is none. What it makes is counted as what AllocObject does is, at the
// room's end (reconcileLimit).
func (h *Heap) ObjectInRoom(shapeID uint32, objFlags uint16) Ref {
	addr := h.cursor
	if ObjectHdrSize > h.limit-addr {
		return RefNull
	}
	h.cursor = addr + ObjectHdrSize
	ref := h.cage.refOf(addr)
	obj := (*[2]uint64)(h.cage.ptrAt(ref))
	obj[0], obj[1] = youngWord(KindObject, objFlags, shapeID), valsWord(RefNull, 0)
	return ref
}

// AllocObject allocates an ordinary Object with inlineCap inline property slots.
func (h *Heap) AllocObject(shapeID uint32, inlineCap uint8) (Ref, error) {
	sz := uintptr(ObjectHdrSize) + uintptr(inlineCap)*ValueSize
	var ref Ref
	var ptr unsafe.Pointer
	if sz <= h.limit-h.cursor {
		addr := h.cursor
		h.cursor = addr + sz
		ref = h.cage.refOf(addr)
		ptr = h.cage.ptrAt(ref)
		obj := (*ObjectHeader)(ptr)
		obj.Kind = KindObject
		obj.Flags = ColorYoung | FlagLogged
		obj.Aux16 = 0
		obj.Aux32 = shapeID
		obj.InlineCap = inlineCap
		obj.Valn = 0
		obj.Extra16 = 0
		if inlineCap > 0 {
			obj.Vals = h.cage.refOf(addr + ObjectHdrSize)
		} else {
			obj.Vals = RefNull
		}
		return ref, nil
	}
	var err error
	ref, err = h.slowAlloc(uint64(sz), KindObject)
	if err != nil {
		return RefNull, err
	}
	obj := h.ObjectHeader(ref)
	obj.Aux32 = shapeID
	obj.InlineCap = inlineCap
	obj.Valn = 0
	obj.Extra16 = 0
	if inlineCap > 0 {
		obj.Vals = h.cage.refOf(h.cage.addrOf(ref) + ObjectHdrSize)
	} else {
		obj.Vals = RefNull
	}
	return ref, nil
}

// AllocObjectBatch allocates len(dst) ordinary KindObjects sharing shapeID,
// inlineCap, and objFlags into dst, advancing *count after each burst so
// any mid-batch collection traces already-populated entries via the pool root.
func (h *Heap) AllocObjectBatch(shapeID uint32, inlineCap uint8, flags uint16, dst []uint32, count *uint64) error {
	sz := uintptr(ObjectHdrSize) + uintptr(inlineCap)*ValueSize
	i := 0
	nDst := len(dst)
	if is64Bit == 1 {
		basePtr := h.cage.basePtr
		baseAddr := h.cage.baseAddr
		hdr0 := youngWord(KindObject, flags, shapeID)
		hdr1Hi := valsWord(RefNull, inlineCap)
		refStep := Ref(sz >> refShift)
		valsDelta := Ref(ObjectHdrSize >> refShift)
		for i < nDst {
			avail := h.limit - h.cursor
			if avail >= sz {
				burst := int(avail / sz)
				if rem := nDst - i; burst > rem {
					burst = rem
				}
				off := h.cursor - baseAddr
				p := unsafe.Add(basePtr, off)
				ref := Ref(off >> refShift)
				sub := dst[i : i+burst]
				if inlineCap > 0 {
					for j := range sub {
						*(*uint64)(p) = hdr0
						*(*uint64)(unsafe.Add(p, 8)) = valsWord(ref+valsDelta, inlineCap)
						sub[j] = uint32(ref)
						p = unsafe.Add(p, sz)
						ref += refStep
					}
				} else {
					for j := range sub {
						*(*uint64)(p) = hdr0
						*(*uint64)(unsafe.Add(p, 8)) = hdr1Hi
						sub[j] = uint32(ref)
						p = unsafe.Add(p, sz)
						ref += refStep
					}
				}
				h.cursor += uintptr(burst) * sz
				i += burst
				*count = uint64(i)
				continue
			}
			ref, err := h.slowAlloc(uint64(sz), KindObject)
			if err != nil {
				return err
			}
			obj := h.ObjectHeader(ref)
			obj.Aux16 = flags
			obj.Aux32 = shapeID
			obj.InlineCap = inlineCap
			obj.Valn = 0
			obj.Extra16 = 0
			if inlineCap > 0 {
				obj.Vals = h.cage.refOf(h.cage.addrOf(ref) + ObjectHdrSize)
			} else {
				obj.Vals = RefNull
			}
			dst[i] = uint32(ref)
			i++
			*count = uint64(i)
		}
		return nil
	}
	for i < nDst {
		var ref Ref
		if sz <= h.limit-h.cursor {
			addr := h.cursor
			h.cursor = addr + sz
			ref = h.cage.refOf(addr)
			obj := (*ObjectHeader)(h.cage.ptrAt(ref))
			obj.Kind = KindObject
			obj.Flags = ColorYoung | FlagLogged
			obj.Aux16 = flags
			obj.Aux32 = shapeID
			obj.InlineCap = inlineCap
			obj.Valn = 0
			obj.Extra16 = 0
			if inlineCap > 0 {
				obj.Vals = h.cage.refOf(addr + ObjectHdrSize)
			} else {
				obj.Vals = RefNull
			}
		} else {
			var err error
			ref, err = h.slowAlloc(uint64(sz), KindObject)
			if err != nil {
				return err
			}
			obj := h.ObjectHeader(ref)
			obj.Aux16 = flags
			obj.Aux32 = shapeID
			obj.InlineCap = inlineCap
			obj.Valn = 0
			obj.Extra16 = 0
			if inlineCap > 0 {
				obj.Vals = h.cage.refOf(h.cage.addrOf(ref) + ObjectHdrSize)
			} else {
				obj.Vals = RefNull
			}
		}
		dst[i] = uint32(ref)
		i++
		*count = uint64(i)
	}
	return nil
}

// AllocSharedArrayBatch allocates len(dst) 32-byte KindArray headers sharing
// an existing ValueArray elements store (elemsRef, length) with shapeID and
// flags (including ObjFlagSharedElems), advancing *count after each burst.
func (h *Heap) AllocSharedArrayBatch(shapeID uint32, elemsRef Ref, length uint32, flags uint16, dst []uint32, count *uint64) error {
	i := 0
	nDst := len(dst)
	if is64Bit == 1 {
		basePtr := h.cage.basePtr
		baseAddr := h.cage.baseAddr
		arrHdr0 := youngWord(KindArray, flags, shapeID)
		word2 := pairWord(uint32(elemsRef), length)
		const sz = uintptr(ArrayHdrSize)
		const refStep = Ref(ArrayHdrSize >> refShift)
		for i < nDst {
			avail := h.limit - h.cursor
			if avail >= sz {
				burst := int(avail / sz)
				if rem := nDst - i; burst > rem {
					burst = rem
				}
				off := h.cursor - baseAddr
				p := unsafe.Add(basePtr, off)
				ref := Ref(off >> refShift)
				sub := dst[i : i+burst]
				for j := range sub {
					*(*uint64)(p) = arrHdr0
					*(*uint64)(unsafe.Add(p, 8)) = 0
					*(*uint64)(unsafe.Add(p, 16)) = word2
					*(*uint64)(unsafe.Add(p, 24)) = 0
					sub[j] = uint32(ref)
					p = unsafe.Add(p, sz)
					ref += refStep
				}
				h.cursor += uintptr(burst) * sz
				i += burst
				*count = uint64(i)
				continue
			}
			ref, err := h.slowAlloc(uint64(sz), KindArray)
			if err != nil {
				return err
			}
			arr := h.ArrayHeader(ref)
			arr.Aux16 = flags
			arr.Aux32 = shapeID
			arr.Vals = RefNull
			arr.InlineCap = 0
			arr.Valn = 0
			arr.Extra16 = 0
			arr.Elems = elemsRef
			arr.Length = length
			arr.ArrayLen = 0
			arr.DensifyAt = 0
			dst[i] = uint32(ref)
			i++
			*count = uint64(i)
		}
		return nil
	}
	for i < nDst {
		ref, err := h.AllocArrayWithFlags(shapeID, 0, flags)
		if err != nil {
			return err
		}
		arr := h.ArrayHeader(ref)
		arr.Elems = elemsRef
		arr.Length = length
		arr.ArrayLen = 0
		dst[i] = uint32(ref)
		i++
		*count = uint64(i)
	}
	return nil
}

// AllocFlatASCIIBatch allocates len(dst) uninitialized KindFlatASCIIString
// objects each with room bytes of inline payload capacity (room <= MaxImmixObjSize-StringHdrSize),
// advancing *count after each burst so any mid-batch collection traces
// already-populated entries via the pool root. Callers overwrite Length,
// ByteLen, and payload bytes before publishing a string to JS.
func (h *Heap) AllocFlatASCIIBatch(room int, dst []uint32, count *uint64) error {
	sz := uintptr(alignUp64(uint64(StringHdrSize)+uint64(room), 8))
	i := 0
	nDst := len(dst)
	if is64Bit == 1 {
		basePtr := h.cage.basePtr
		baseAddr := h.cage.baseAddr
		hdr0 := youngWord(KindFlatASCIIString, StrFlagASCII, 0)
		hdr1 := pairWord(uint32(room), uint32(room))
		refStep := Ref(sz >> refShift)
		for i < nDst {
			avail := h.limit - h.cursor
			if avail >= sz {
				burst := int(avail / sz)
				if rem := nDst - i; burst > rem {
					burst = rem
				}
				off := h.cursor - baseAddr
				p := unsafe.Add(basePtr, off)
				ref := Ref(off >> refShift)
				sub := dst[i : i+burst]
				for j := range sub {
					*(*uint64)(p) = hdr0
					*(*uint64)(unsafe.Add(p, 8)) = hdr1
					// What a string leaves of its room is no object's.
					clear(unsafe.Slice((*uint64)(unsafe.Add(p, 16)), (sz-16)/8))
					sub[j] = uint32(ref)
					p = unsafe.Add(p, sz)
					ref += refStep
				}
				h.cursor += uintptr(burst) * sz
				i += burst
				*count = uint64(i)
				continue
			}
			ref, err := h.slowAlloc(uint64(sz), KindFlatASCIIString)
			if err != nil {
				return err
			}
			sh := (*StringHeader)(h.cage.ptrAt(ref))
			sh.Aux16 = StrFlagASCII
			sh.Aux32 = 0
			sh.Length = uint32(room)
			sh.ByteLen = uint32(room)
			clear(unsafe.Slice((*uint64)(unsafe.Add(unsafe.Pointer(sh), 16)), (sz-16)/8))
			dst[i] = uint32(ref)
			i++
			*count = uint64(i)
		}
		return nil
	}
	for i < nDst {
		ref, _, err := h.AllocFlatASCIIBytes(room)
		if err != nil {
			return err
		}
		dst[i] = uint32(ref)
		i++
		*count = uint64(i)
	}
	return nil
}

// AllocArrayOf allocates an array of n elements, from 1 to CardThreshold, and
// their store with it: what AllocArrayWithFlags, AllocValueArray and
// ObjSetElems make in three calls, each field written once. The elements are
// 0; the second result is where they lie.
func (h *Heap) AllocArrayOf(shapeID uint32, inlineCap uint8, objFlags uint16, n uint32) (Ref, *[maxValues]Value, error) {
	head := uintptr(ArrayHdrSize) + uintptr(inlineCap)*ValueSize
	size := head + ValueArrayHdrSize + uintptr(n)*ValueSize
	if size > h.limit-h.cursor || n > CardThreshold {
		ref, err := h.AllocArrayWithFlags(shapeID, inlineCap, objFlags)
		if err != nil {
			return RefNull, nil, err
		}
		store, err := h.AllocValueArray(KindValueArray, n)
		if err != nil {
			return RefNull, nil, err
		}
		elems := (*[maxValues]Value)(unsafe.Add(h.cage.ptrAt(store), ValueArrayHdrSize))
		clear(elems[:n])
		h.ValueArrayHeader(store).InitLen = n
		h.ObjSetElems(ref, store)
		return ref, elems, nil
	}
	addr := h.cursor
	h.cursor = addr + size
	ref := h.cage.refOf(addr)
	p := h.cage.ptrAt(ref)
	a := (*ArrayHeader)(p)
	a.Kind = KindArray
	a.Flags = ColorYoung | FlagLogged
	a.Aux16 = objFlags
	a.Aux32 = shapeID
	a.Vals = h.cage.refOf(addr + ArrayHdrSize)
	a.InlineCap = inlineCap
	a.Valn = 0
	a.Extra16 = 0
	a.Elems = h.cage.refOf(addr + head + ValueArrayHdrSize)
	a.Length = n
	a.ArrayLen = 0
	a.DensifyAt = 0
	va := (*ValueArrayHeader)(unsafe.Add(p, head))
	va.Kind = KindValueArray
	va.Flags = ColorYoung | FlagLogged
	va.Aux16 = 0
	va.Aux32 = 0
	va.AllocCap = n
	va.InitLen = n
	elems := (*[maxValues]Value)(unsafe.Add(p, head+ValueArrayHdrSize))
	for i := range elems[:n] {
		elems[i] = 0
	}
	return ref, elems, nil
}

// AllocStringBatch allocates len(dst) strings of kind, ropes or slices of size
// bytes, whose words past the header are all 0, advancing *count after each
// burst as AllocFlatASCIIBatch does. Callers write them before a script has them.
func (h *Heap) AllocStringBatch(kind Kind, size uintptr, flags uint16, dst []uint32, count *uint64) error {
	for i := 0; i < len(dst); {
		if n := (h.limit - h.cursor) / size; is64Bit == 1 && n != 0 {
			sub := dst[i:min(len(dst), i+int(n))]
			ref := h.cage.refOf(h.cursor)
			p := h.cage.ptrAt(ref)
			for j := range sub {
				*(*uint64)(p) = youngWord(kind, flags, 0)
				*(*uint64)(unsafe.Add(p, 8)) = 0
				*(*uint64)(unsafe.Add(p, 16)) = 0
				if size == SliceStringSize {
					*(*uint64)(unsafe.Add(p, 24)) = 0
				}
				sub[j] = uint32(ref)
				p = unsafe.Add(p, size)
				ref += Ref(size >> refShift)
			}
			h.cursor += uintptr(len(sub)) * size
			i += len(sub)
			*count = uint64(i)
			continue
		}
		ref, err := h.AllocImmix(uint64(size), kind)
		if err != nil {
			return err
		}
		p := h.cage.ptrAt(ref)
		(*StringHeader)(p).Aux16 = flags
		clear(unsafe.Slice((*uint64)(unsafe.Add(p, 8)), size/8-1))
		dst[i] = uint32(ref)
		i++
		*count = uint64(i)
	}
	return nil
}

// AllocArrayBatch allocates len(dst) dense KindArray objects (inlineCap=0,
// InitLen=0, Length=0, ArrayLen=0) sharing shapeID, elemCap, and flags,
// advancing *count after each burst so any mid-batch collection traces
// already-populated entries via the pool root.
func (h *Heap) AllocArrayBatch(shapeID uint32, elemCap uint32, flags uint16, dst []uint32, count *uint64) error {
	i := 0
	nDst := len(dst)
	if is64Bit == 1 && elemCap <= CardThreshold {
		vaSz := uintptr(0)
		if elemCap > 0 {
			vaSz = uintptr(ValueArrayHdrSize) + uintptr(elemCap)*ValueSize
		}
		pairSz := uintptr(ArrayHdrSize) + vaSz
		if pairSz <= MaxImmixObjSize {
			basePtr := h.cage.basePtr
			baseAddr := h.cage.baseAddr
			arrHdr0 := youngWord(KindArray, flags, shapeID)
			vaHdr0 := youngWord(KindValueArray, 0, 0)
			vaHdr1 := pairWord(elemCap, 0) // AllocCap=elemCap, InitLen=0
			refStep := Ref(pairSz >> refShift)
			elemsDelta := Ref((ArrayHdrSize + ValueArrayHdrSize) >> refShift)
			for i < nDst {
				avail := h.limit - h.cursor
				if avail >= pairSz {
					burst := int(avail / pairSz)
					if rem := nDst - i; burst > rem {
						burst = rem
					}
					off := h.cursor - baseAddr
					p := unsafe.Add(basePtr, off)
					ref := Ref(off >> refShift)
					sub := dst[i : i+burst]
					if elemCap > 0 {
						for j := range sub {
							*(*uint64)(p) = arrHdr0
							*(*uint64)(unsafe.Add(p, 8)) = 0
							*(*uint64)(unsafe.Add(p, 16)) = pairWord(uint32(ref+elemsDelta), 0)
							*(*uint64)(unsafe.Add(p, 24)) = 0
							*(*uint64)(unsafe.Add(p, ArrayHdrSize)) = vaHdr0
							*(*uint64)(unsafe.Add(p, ArrayHdrSize+8)) = vaHdr1
							sub[j] = uint32(ref)
							p = unsafe.Add(p, pairSz)
							ref += refStep
						}
					} else {
						for j := range sub {
							*(*uint64)(p) = arrHdr0
							*(*uint64)(unsafe.Add(p, 8)) = 0
							*(*uint64)(unsafe.Add(p, 16)) = 0
							*(*uint64)(unsafe.Add(p, 24)) = 0
							sub[j] = uint32(ref)
							p = unsafe.Add(p, pairSz)
							ref += refStep
						}
					}
					h.cursor += uintptr(burst) * pairSz
					i += burst
					*count = uint64(i)
					continue
				}
				ref, err := h.AllocArrayWithFlags(shapeID, 0, flags)
				if err != nil {
					return err
				}
				if elemCap > 0 {
					store, err := h.AllocValueArray(KindValueArray, elemCap)
					if err != nil {
						return err
					}
					h.ObjSetElems(ref, store)
				}
				dst[i] = uint32(ref)
				i++
				*count = uint64(i)
			}
			return nil
		}
	}
	for i < nDst {
		ref, err := h.AllocArrayWithFlags(shapeID, 0, flags)
		if err != nil {
			return err
		}
		if elemCap > 0 {
			store, err := h.AllocValueArray(KindValueArray, elemCap)
			if err != nil {
				return err
			}
			h.ObjSetElems(ref, store)
		}
		dst[i] = uint32(ref)
		i++
		*count = uint64(i)
	}
	return nil
}

// AllocArrayWithFlags allocates a KindArray with inlineCap inline slots and
// initial objFlags in Aux16.
func (h *Heap) AllocArrayWithFlags(shapeID uint32, inlineCap uint8, objFlags uint16) (Ref, error) {
	sz := uintptr(ArrayHdrSize) + uintptr(inlineCap)*ValueSize
	if sz <= h.limit-h.cursor {
		addr := h.cursor
		h.cursor = addr + sz
		ref := h.cage.refOf(addr)
		p := h.cage.ptrAt(ref)
		*(*uint64)(p) = youngWord(KindArray, objFlags, shapeID)
		var word1 uint64
		if inlineCap > 0 {
			word1 = valsWord(h.cage.refOf(addr+ArrayHdrSize), inlineCap)
		}
		*(*uint64)(unsafe.Add(p, 8)) = word1
		*(*uint64)(unsafe.Add(p, 16)) = 0
		*(*uint64)(unsafe.Add(p, 24)) = 0
		return ref, nil
	}
	return h.allocArraySlow(shapeID, inlineCap, objFlags, sz)
}

//go:noinline
func (h *Heap) allocArraySlow(shapeID uint32, inlineCap uint8, objFlags uint16, sz uintptr) (Ref, error) {
	ref, err := h.slowAlloc(uint64(sz), KindArray)
	if err != nil {
		return RefNull, err
	}
	arr := h.ArrayHeader(ref)
	arr.Aux16 = objFlags
	arr.Aux32 = shapeID
	arr.InlineCap = inlineCap
	arr.Valn = 0
	arr.Extra16 = 0
	arr.Elems = RefNull
	arr.Length = 0
	arr.ArrayLen = 0
	arr.DensifyAt = 0
	if inlineCap > 0 {
		arr.Vals = h.cage.refOf(h.cage.addrOf(ref) + ArrayHdrSize)
	} else {
		arr.Vals = RefNull
	}
	return ref, nil
}

// AllocExotic allocates an Exotic object (or ordinary object with ObjFlagHasExt).
// A typed array's View has what the memory had: its maker writes it before
// anything runs, and gives inlineCap 0.
func (h *Heap) AllocExotic(kind Kind, shapeID uint32, inlineCap uint8, objFlags uint16) (Ref, error) {
	sz := uintptr(ExoticHdrSize) + uintptr(inlineCap)*ValueSize + exoticTail(kind)
	if sz <= h.limit-h.cursor {
		addr := h.cursor
		h.cursor = addr + sz
		ref := h.cage.refOf(addr)
		p := h.cage.ptrAt(ref)
		*(*uint64)(p) = youngWord(kind, objFlags, shapeID)
		var word1 uint64
		if inlineCap > 0 {
			word1 = valsWord(h.cage.refOf(addr+ExoticHdrSize), inlineCap)
		}
		*(*uint64)(unsafe.Add(p, 8)) = word1
		*(*uint64)(unsafe.Add(p, 16)) = 0
		*(*uint64)(unsafe.Add(p, 24)) = 0
		return ref, nil
	}
	return h.allocExoticSlow(kind, shapeID, inlineCap, objFlags, sz)
}

// AllocWithExtern is AllocExotic and AttachExtern in one, for an object of no
// inline properties and a payload that data points to, of size bytes, its
// type's, charged at charge bytes, which are those and what else it keeps on
// Go's heap: an object that a built-in makes with its state. What is known of the
// two is not asked: that the object is young, which of its fields has the
// payload, how large that is, and that it is on Go's heap. It is RefNull where
// there is no room.
//
// Whatever is to grow first is allocWithExternSlow's, so that this calls
// nothing.
func (h *Heap) AllocWithExtern(kind Kind, shapeID uint32, objFlags uint16, data any, size uintptr, charge uint64) Ref {
	t := &h.externs
	young, handle := len(h.youngExterns), t.n
	free := len(t.freeList)
	sz := ExoticHdrSize + exoticTail(kind)
	if sz > h.limit-h.cursor || young == cap(h.youngExterns) ||
		free == 0 && int(handle/externChunk) == len(t.chunks) {
		return h.allocWithExternSlow(kind, shapeID, objFlags, data, charge)
	}
	if free != 0 {
		handle = t.freeList[free-1]
		t.freeList = t.freeList[:free-1]
	} else {
		t.n = handle + 1
	}
	addr := h.cursor
	h.cursor = addr + sz
	ref := h.cage.refOf(addr)
	s := t.at(handle)
	s.Data, s.bytes, s.handle, s.owner, s.inUse = data, charge, handle, ref, true
	t.goBytes += charge
	p := h.cage.ptrAt(ref)
	*(*uint64)(p) = youngWord(kind, objFlags, shapeID) | externWord()
	*(*uint64)(unsafe.Add(p, 8)) = 0
	*(*uint64)(unsafe.Add(p, 16)) = 0
	*(*uint64)(unsafe.Add(p, 24)) = uint64(uintptr(unsafe.Pointer(s)))
	pages := uint32(0)
	if h.goStack.on {
		pages = pagesAt((*[2]uintptr)(unsafe.Pointer(&data))[1], size)
	}
	h.youngExterns = h.youngExterns[:young+1]
	h.youngExterns[young] = youngExtern{ref, pages}
	h.externAllocated += charge
	h.allocSinceMinor += 2 * charge // payloadGrew
	if h.gcDue || h.allocSinceMinor >= h.payloadsAt {
		h.payloadMade(ref, charge)
	}
	return ref
}

// AllocFunctionWithExtern is AllocWithExtern for a function of Go's, with values
// Values of its own (FuncValues), undefined yet, and of the realm whose record
// is realm. Its payload is charged at charge bytes.
func (h *Heap) AllocFunctionWithExtern(shapeID uint32, objFlags, values uint16, realm uint32, data any, size uintptr, charge uint64) Ref {
	t := &h.externs
	young, free := len(h.youngExterns), len(t.freeList)
	sz := FunctionHdrSize + uintptr(values)*ValueSize
	if sz > h.limit-h.cursor || sz > MaxImmixObjSize || young == cap(h.youngExterns) || free == 0 && int(t.n/externChunk) == len(t.chunks) {
		ref, err := h.AllocFunctionWithFlags(shapeID, 0, values, FuncFlagValues)
		if err != nil {
			return RefNull
		}
		fn := h.FunctionHeader(ref)
		fn.Aux16, fn.Realm = objFlags, realm
		h.AttachExtern(ref, data, charge)
		return ref
	}
	addr := h.cursor
	h.cursor = addr + sz
	ref := h.cage.refOf(addr)
	s := t.alloc(ref, data, charge)
	p := h.cage.ptrAt(ref)
	*(*uint64)(p) = youngWord(KindFunction, objFlags, shapeID) | externWord()
	*(*uint64)(unsafe.Add(p, 8)) = 0
	*(*uint64)(unsafe.Add(p, 16)) = 0
	*(*uint64)(unsafe.Add(p, 24)) = uint64(uintptr(unsafe.Pointer(s)))
	*(*uint64)(unsafe.Add(p, 32)) = 0
	fn := (*FunctionHeader)(p)
	fn.pad, fn.Realm = 0, realm
	if values != 0 {
		fn.Extra16, fn.FuncFlags = values, FuncFlagValues
		for at := uintptr(FunctionHdrSize); at < sz; at += ValueSize {
			*(*Value)(unsafe.Add(p, at)) = Undefined
		}
	}
	pages := uint32(0)
	if h.goStack.on {
		pages = pagesAt((*[2]uintptr)(unsafe.Pointer(&data))[1], size)
	}
	h.youngExterns = h.youngExterns[:young+1]
	h.youngExterns[young] = youngExtern{ref, pages}
	h.payloadGrew(ref, charge)
	return ref
}

//go:noinline
func (h *Heap) allocWithExternSlow(kind Kind, shapeID uint32, objFlags uint16, data any, charge uint64) Ref {
	ref, err := h.AllocExotic(kind, shapeID, 0, objFlags)
	if err != nil {
		return RefNull
	}
	h.AttachExtern(ref, data, charge)
	return ref
}

//go:noinline
func (h *Heap) allocExoticSlow(kind Kind, shapeID uint32, inlineCap uint8, objFlags uint16, sz uintptr) (Ref, error) {
	ref, err := h.slowAlloc(uint64(sz), kind)
	if err != nil {
		return RefNull, err
	}
	ex := h.ExoticHeader(ref)
	ex.Aux16 = objFlags
	ex.Aux32 = shapeID
	ex.InlineCap = inlineCap
	ex.Valn = 0
	ex.Extra16 = 0
	ex.Elems = RefNull
	ex.Length = 0
	ex.Extern = 0
	if inlineCap > 0 {
		ex.Vals = h.cage.refOf(h.cage.addrOf(ref) + ExoticHdrSize)
	} else {
		ex.Vals = RefNull
	}
	return ref, nil
}

// initYoung writes the header of a young function where it lies, on memory that
// had something else: every field but Extern, Template, FuncFlags and Realm,
// which are its caller's to write.
//
// An allocation writes its fields so, one by one, and not as a literal stored
// through the pointer: Go puts a literal of more than a few words together on the
// stack, a field at a time, and copies it from there 16 bytes at a time, reads
// that wait until the writes they cover have left the processor's store buffer.
func (fn *FunctionHeader) initYoung(aux16 uint16, shapeID uint32, inlineCap uint8, count uint16) {
	fn.Kind, fn.Flags, fn.Aux16, fn.Aux32 = KindFunction, ColorYoung|FlagLogged, aux16, shapeID
	fn.Vals, fn.InlineCap, fn.Valn, fn.Extra16 = RefNull, inlineCap, 0, count
	fn.Elems, fn.Length, fn.pad = RefNull, 0, 0
}

// AllocFunction allocates a Function object with inlineCap inline property slots
// and captures capture Ref slots (initialized to RefNull).
func (h *Heap) AllocFunction(shapeID uint32, inlineCap uint8, captures uint16) (Ref, error) {
	// Captures live at FunctionHdrSize, inline props (if any) after captures.
	capBytes := uintptr((uint64(captures)*CaptureRefSize + 7) &^ 7)
	sz := uintptr(FunctionHdrSize) + capBytes + uintptr(inlineCap)*ValueSize
	if sz <= MaxImmixObjSize && sz <= h.limit-h.cursor {
		addr := h.cursor
		h.cursor = addr + sz
		ref := h.cage.refOf(addr)
		ptr := h.cage.ptrAt(ref)
		fn := (*FunctionHeader)(ptr)
		fn.initYoung(0, shapeID, inlineCap, captures)
		fn.Extern, fn.Template, fn.FuncFlags, fn.Realm = 0, 0, 0, 0
		if capBytes > 0 {
			for off := uintptr(0); off < capBytes; off += 8 {
				*(*uint64)(unsafe.Add(ptr, FunctionHdrSize+off)) = 0
			}
		}
		if inlineCap > 0 {
			fn.Vals = h.cage.refOf(addr + FunctionHdrSize + capBytes)
		}
		return ref, nil
	}
	ref, err := h.AllocDynamic(uint64(sz), KindFunction)
	if err != nil {
		return RefNull, err
	}
	ptr := h.cage.ptrAt(ref)
	fn := (*FunctionHeader)(ptr)
	fn.Aux16 = 0
	fn.Aux32 = shapeID
	fn.InlineCap = inlineCap
	fn.Valn = 0
	fn.Extra16 = captures
	fn.Elems = RefNull
	fn.Length = 0
	fn.Extern = 0
	fn.Template = 0
	fn.FuncFlags = 0
	fn.pad, fn.Realm = 0, 0
	if capBytes > 0 {
		zeroRegion(unsafe.Add(ptr, FunctionHdrSize), capBytes)
	}
	if inlineCap > 0 {
		fn.Vals = h.cage.refOf(h.cage.addrOf(ref) + FunctionHdrSize + capBytes)
	} else {
		fn.Vals = RefNull
	}
	return ref, nil
}

// AllocFunctionWithFlags allocates a Function object with the specified
// FuncFlags (plain script function, or one with Values at the end of its captures' region,
// undefined yet: FunctionValues).
func (h *Heap) AllocFunctionWithFlags(shapeID uint32, inlineCap uint8, captures uint16, funcFlags uint32) (Ref, error) {
	if captures == 0 {
		funcFlags &^= FuncFlagValues
	}
	if funcFlags == 0 {
		return h.AllocFunction(shapeID, inlineCap, captures)
	}
	capBytes := uintptr(FunctionCaptureBytes(funcFlags, captures))
	sz := uintptr(FunctionHdrSize) + capBytes + uintptr(inlineCap)*ValueSize
	ref, err := h.AllocDynamic(uint64(sz), KindFunction)
	if err != nil {
		return RefNull, err
	}
	ptr := h.cage.ptrAt(ref)
	fn := (*FunctionHeader)(ptr)
	fn.Aux16 = 0
	fn.Aux32 = shapeID
	fn.InlineCap = inlineCap
	fn.Valn = 0
	fn.Extra16 = captures
	fn.Elems = RefNull
	fn.Length = 0
	fn.Extern = 0
	fn.Template = 0
	fn.FuncFlags = funcFlags
	fn.pad, fn.Realm = 0, 0
	zeroRegion(unsafe.Add(ptr, FunctionHdrSize), capBytes)
	for i, n := uintptr(1), uintptr(FunctionValues(funcFlags, captures)); i <= n; i++ {
		*(*Value)(unsafe.Add(ptr, FunctionHdrSize+capBytes-i*ValueSize)) = Undefined
	}
	if inlineCap > 0 {
		fn.Vals = h.cage.refOf(h.cage.addrOf(ref) + FunctionHdrSize + capBytes)
	} else {
		fn.Vals = RefNull
	}
	return ref, nil
}

// AllocClosure allocates a function of n captures, none yet, that shares the
// payload of s with the other functions of its template: of the shape, the
// flags (Aux16) and the realm given, an arrow or not.
func (h *Heap) AllocClosure(shapeID uint32, aux16 uint16, n int, arrow bool, realm, template uint32, s *ExternSlot) (Ref, error) {
	flags, count := FunctionCaptureCount(n)
	if arrow {
		flags |= FuncFlagArrow
	}
	capBytes := uintptr(FunctionCaptureBytes(flags, count))
	word := uint64(uintptr(unsafe.Pointer(s)))
	if sz := FunctionHdrSize + capBytes; sz <= MaxImmixObjSize && sz <= h.limit-h.cursor {
		addr := h.cursor
		h.cursor = addr + sz
		ref := h.cage.refOf(addr)
		ptr := h.cage.ptrAt(ref)
		fn := (*FunctionHeader)(ptr)
		fn.initYoung(aux16, shapeID, 0, count)
		fn.Extern, fn.Template, fn.FuncFlags, fn.Realm = word, template, flags, realm
		for off := uintptr(0); off < capBytes; off += 8 {
			*(*uint64)(unsafe.Add(ptr, FunctionHdrSize+off)) = 0
		}
		if arrow {
			*(*Value)(unsafe.Add(ptr, sz-ValueSize)) = Undefined
		}
		return ref, nil
	}
	ref, err := h.AllocFunctionWithFlags(shapeID, 0, count, flags)
	if err != nil {
		return RefNull, err
	}
	fn := h.FunctionHeader(ref)
	fn.Aux16, fn.Template, fn.Extern, fn.Realm = aux16, template, word, realm
	return ref, nil
}

// FuncCaptures returns where the references of fn's captures lie, and how many
// they are, 0 of a function that has none. What it stores after a collection
// may have come takes the object barrier.
func (h *Heap) FuncCaptures(fn Ref) (unsafe.Pointer, int) {
	ptr := h.cage.ptrAt(fn)
	hdr := (*FunctionHeader)(ptr)
	return unsafe.Add(ptr, FunctionHdrSize), FunctionCaptures(hdr.FuncFlags, hdr.Extra16)
}

// FuncArrowThis is where the arrow fn has the this it captured.
func (h *Heap) FuncArrowThis(fn Ref) *Value {
	hdr := h.FunctionHeader(fn)
	return (*Value)(unsafe.Add(unsafe.Pointer(hdr), FunctionHdrSize+uintptr(FunctionCaptureBytes(hdr.FuncFlags, hdr.Extra16))-ValueSize))
}

// FuncValues are the Values that fn has beside its captures' references
// (FunctionValues). What is stored there after a collection may have come takes
// the object barrier.
func (h *Heap) FuncValues(fn Ref) []Value {
	hdr := h.FunctionHeader(fn)
	n := FunctionValues(hdr.FuncFlags, hdr.Extra16)
	end := FunctionHdrSize + uintptr(FunctionCaptureBytes(hdr.FuncFlags, hdr.Extra16))
	return unsafe.Slice((*Value)(unsafe.Add(unsafe.Pointer(hdr), end-uintptr(n)*ValueSize)), n)
}

// SetFuncArrowThis writes the lexThis/cell Value word of an arrow function
// and runs the object barrier.
func (h *Heap) SetFuncArrowThis(fn Ref, val Value) {
	*h.FuncArrowThis(fn) = val
	if val.IsHeapRef() {
		h.ObjectBarrier(fn)
	}
}

// SymbolHeader returns the SymbolObj header at ref.
func (h *Heap) SymbolHeader(ref Ref) *SymbolObj {
	return (*SymbolObj)(h.cage.ptrAt(ref))
}

// AllocAccessor allocates a 16-byte getter/setter pair.
func (h *Heap) AllocAccessor(getter, setter Ref) (Ref, error) {
	ref, err := h.AllocImmix(AccessorSize, KindAccessor)
	if err != nil {
		return RefNull, err
	}
	acc := (*AccessorObj)(h.cage.ptrAt(ref))
	acc.Getter = getter
	acc.Setter = setter
	return ref, nil
}

// AccessorHeader returns the AccessorObj header at ref.
func (h *Heap) AccessorHeader(ref Ref) *AccessorObj {
	return (*AccessorObj)(h.cage.ptrAt(ref))
}

// AllocHeapBigInt allocates a HeapBigInt with sign neg and 64-bit magnitude words.
func (h *Heap) AllocHeapBigInt(neg bool, words []uint64) (Ref, error) {
	sz := alignUp64(uint64(HeapBigIntHdrSize)+uint64(len(words))*8, 8)
	ref, err := h.AllocDynamic(sz, KindHeapBigInt)
	if err != nil {
		return RefNull, err
	}
	ptr := h.cage.ptrAt(ref)
	bi := (*HeapBigIntObj)(ptr)
	if neg {
		bi.Aux16 = 1
	} else {
		bi.Aux16 = 0
	}
	bi.Aux32 = uint32(len(words))
	bi.Pad = 0
	if len(words) > 0 {
		dst := unsafe.Slice((*uint64)(unsafe.Add(ptr, HeapBigIntHdrSize)), len(words))
		copy(dst, words)
	}
	return ref, nil
}

// HeapBigIntParts returns the sign and 64-bit magnitude limbs of a HeapBigInt.
func (h *Heap) HeapBigIntParts(ref Ref) (neg bool, words []uint64) {
	ptr := h.cage.ptrAt(ref)
	bi := (*HeapBigIntObj)(ptr)
	neg = bi.Aux16&1 != 0
	if bi.Aux32 > 0 {
		words = unsafe.Slice((*uint64)(unsafe.Add(ptr, HeapBigIntHdrSize)), bi.Aux32)
	}
	return neg, words
}

// AllocHeapBigIntUint allocates a HeapBigInt from bignum's []uint magnitude
// words (64-bit limbs on 64-bit, little-endian 32-bit limbs packed into 64-bit
// slots on 32-bit) and returns its Ref.
func (h *Heap) AllocHeapBigIntUint(neg bool, words []uint) (Ref, error) {
	ref, dst, err := h.AllocHeapBigIntCap(len(words))
	if err != nil {
		return RefNull, err
	}
	copy(dst, words)
	h.FinishHeapBigIntUint(ref, neg, len(words))
	return ref, nil
}

// AllocHeapBigIntCap allocates a HeapBigInt with room for at least nUintWords
// uint limbs and returns its Ref and writable limb slice. The caller must call
// FinishHeapBigIntUint with the final normalized length and sign.
func (h *Heap) AllocHeapBigIntCap(nUintWords int) (Ref, []uint, error) {
	var n64 int
	if bits.UintSize == 64 {
		n64 = nUintWords
	} else {
		n64 = (nUintWords + 1) / 2
	}
	sz := alignUp64(uint64(HeapBigIntHdrSize)+uint64(n64)*8, 8)
	ref, err := h.AllocDynamic(sz, KindHeapBigInt)
	if err != nil {
		return RefNull, nil, err
	}
	ptr := h.cage.ptrAt(ref)
	bi := (*HeapBigIntObj)(ptr)
	bi.Aux16 = 0
	bi.Aux32 = uint32(n64)
	bi.Pad = uint64(n64) // record allocated 64-bit limb capacity so AllocSize stays exact after shrink
	if nUintWords == 0 {
		return ref, nil, nil
	}
	// Clear the last 64-bit slot in case 32-bit odd nUintWords leaves the upper half unused.
	if bits.UintSize == 32 && n64 > 0 {
		*(*uint64)(unsafe.Add(ptr, HeapBigIntHdrSize+uintptr(n64-1)*8)) = 0
	}
	dst := unsafe.Slice((*uint)(unsafe.Add(ptr, HeapBigIntHdrSize)), nUintWords)
	return ref, dst, nil
}

// FinishHeapBigIntUint sets the final sign and normalized []uint limb length
// of a HeapBigInt allocated with AllocHeapBigIntCap.
func (h *Heap) FinishHeapBigIntUint(ref Ref, neg bool, nUintWords int) {
	ptr := h.cage.ptrAt(ref)
	bi := (*HeapBigIntObj)(ptr)
	if neg && nUintWords > 0 {
		bi.Aux16 = 1
	} else {
		bi.Aux16 = 0
	}
	if bits.UintSize == 64 {
		bi.Aux32 = uint32(nUintWords)
	} else {
		n64 := (nUintWords + 1) / 2
		if nUintWords&1 == 1 && n64 > 0 {
			// Zero the unused upper 32 bits of the final 64-bit limb.
			limbs := unsafe.Slice((*uint)(unsafe.Add(ptr, HeapBigIntHdrSize)), n64*2)
			limbs[nUintWords] = 0
		}
		bi.Aux32 = uint32(n64)
	}
}

// AllocHeapBigIntWord allocates a BigInt of one word that is not zero, on a
// 64-bit machine.
func (h *Heap) AllocHeapBigIntWord(neg bool, w uint64) Ref {
	const size = HeapBigIntHdrSize + 8
	var ref Ref
	if size <= h.limit-h.cursor {
		ref = h.cage.refOf(h.cursor)
		h.cursor += size
	} else {
		var err error
		if ref, err = h.slowAlloc(size, KindHeapBigInt); err != nil {
			panic(err)
		}
	}
	sign := uint16(0)
	if neg {
		sign = BigNeg
	}
	b := h.HeapBigInt(ref)
	*(*uint64)(unsafe.Pointer(b)) = youngWord(KindHeapBigInt, sign, 1)
	b.Pad = 1
	b.SetWord(w)
	return ref
}

// HeapBigInt is ref's header, its words behind it.
func (h *Heap) HeapBigInt(ref Ref) *HeapBigIntObj { return (*HeapBigIntObj)(h.cage.ptrAt(ref)) }

// HeapBigIntSole reports whether ref is marked as solely owned by its local
// (bit 1 of Aux16, clear on newly finished BigInts).
func (h *Heap) HeapBigIntSole(ref Ref) bool {
	return (*HeapBigIntObj)(h.cage.ptrAt(ref)).Aux16&2 != 0
}

// SetHeapBigIntSole sets or clears the sole-ownership mark on ref.
func (h *Heap) SetHeapBigIntSole(ref Ref, sole bool) {
	bi := (*HeapBigIntObj)(h.cage.ptrAt(ref))
	if sole {
		bi.Aux16 |= 2
	} else {
		bi.Aux16 &^= 2
	}
}

// HeapBigIntUintParts returns the sign and normalized []uint magnitude words
// of a HeapBigInt (zero-copy on both 64-bit and little-endian 32-bit).
func (h *Heap) HeapBigIntUintParts(ref Ref) (neg bool, words []uint) {
	if ref == RefNull {
		return false, nil
	}
	ptr := h.cage.ptrAt(ref)
	bi := (*HeapBigIntObj)(ptr)
	neg = bi.Aux16&1 != 0
	n64 := int(bi.Aux32)
	if n64 == 0 {
		return neg, nil
	}
	if bits.UintSize == 64 {
		return neg, unsafe.Slice((*uint)(unsafe.Add(ptr, HeapBigIntHdrSize)), n64)
	}
	w := unsafe.Slice((*uint)(unsafe.Add(ptr, HeapBigIntHdrSize)), n64*2)
	if w[len(w)-1] == 0 {
		w = w[:len(w)-1]
	}
	return neg, w
}

// RecordWordHeader returns the RecordWordObj header at ref.
func (h *Heap) RecordWordHeader(ref Ref) *RecordWordObj {
	return (*RecordWordObj)(h.cage.ptrAt(ref))
}

// AllocCell allocates a 16-byte captured-variable Cell initialized to val.
func (h *Heap) AllocCell(val Value) (Ref, error) {
	if CellSize <= h.limit-h.cursor {
		addr := h.cursor
		h.cursor = addr + CellSize
		ref := h.cage.refOf(addr)
		c := (*CellHeader)(h.cage.ptrAt(ref))
		c.Kind = KindCell
		c.Flags = ColorYoung | FlagLogged
		c.Aux16 = 0
		c.Aux32 = uint32(h.cage.refOf(addr + 8))
		c.Value = val
		return ref, nil
	}
	ref, err := h.slowAlloc(CellSize, KindCell)
	if err != nil {
		return RefNull, err
	}
	c := h.CellHeader(ref)
	c.Aux16 = 0 // closed by default
	c.Aux32 = uint32(h.cage.refOf(h.cage.addrOf(ref) + 8))
	c.Value = val
	return ref, nil
}

// AllocFlatASCIIString allocates an ASCII flat string containing s.
func (h *Heap) AllocFlatASCIIString(s string) (Ref, error) {
	sz := alignUp64(uint64(StringHdrSize)+uint64(len(s)), 8)
	if sz <= MaxImmixObjSize && uintptr(sz) <= h.limit-h.cursor {
		addr := h.cursor
		h.cursor = addr + uintptr(sz)
		ref := h.cage.refOf(addr)
		ptr := h.cage.ptrAt(ref)
		sh := (*StringHeader)(ptr)
		sh.Kind = KindFlatASCIIString
		sh.Flags = ColorYoung | FlagLogged
		sh.Aux16 = StrFlagASCII
		sh.Aux32 = 0
		sh.Length = uint32(len(s))
		sh.ByteLen = uint32(len(s))
		if len(s) > 0 {
			copy(unsafe.Slice((*byte)(unsafe.Add(ptr, StringHdrSize)), len(s)), s)
		}
		return ref, nil
	}
	h.alignLong(sz, KindFlatASCIIString)
	ref, err := h.allocDynamicNoZero(sz, KindFlatASCIIString)
	if err != nil {
		return RefNull, err
	}
	sh := (*StringHeader)(h.cage.ptrAt(ref))
	sh.Aux16 = StrFlagASCII
	sh.Length = uint32(len(s))
	sh.ByteLen = uint32(len(s))
	if len(s) > 0 {
		dst := unsafe.Slice((*byte)(unsafe.Add(h.cage.ptrAt(ref), StringHdrSize)), len(s))
		copy(dst, s)
	}
	return ref, nil
}

// AllocExternString allocates a 32-byte Go-backed external string and attaches
// its Go string backing to externTable.
func (h *Heap) AllocExternString(s string, utf16Len uint32) (Ref, error) {
	ref, err := h.AllocImmix(ExternStringSize, KindExternString)
	if err != nil {
		return RefNull, err
	}
	es := (*ExternStringObj)(h.cage.ptrAt(ref))
	es.Length = utf16Len
	es.ByteLen = uint32(len(s))
	es.Units16 = RefNull
	if len(s) > 0 {
		es.DataPtr = uint64(uintptr(unsafe.Pointer(unsafe.StringData(s))))
	} else {
		es.DataPtr = 0
	}
	h.AttachExtern(ref, s, uint64(len(s)))
	return ref, nil
}

// BuilderBuf is what a string builder has on Go's heap: the bytes its text
// lies in, with room for more, by one pointer as its payload (AttachExtern).
// It is 16 bytes, less than a slice.
type BuilderBuf struct {
	_   [0]func()
	p   *byte
	n   uint32 // the text's bytes as the buffer was made
	cap uint32
}

// builderRoom is the least room of a buffer. That of a text of half as much or
// less lies behind its BuilderBuf (shortBuilder), in one allocation of 80 bytes,
// which is one of Go's sizes.
const builderRoom = 64

type shortBuilder struct {
	BuilderBuf
	room [builderRoom]byte
}

// NewBuilderBuf makes the buffer of a text of n bytes, for the caller to write
// (Bytes), with room for as many more at least.
func NewBuilderBuf(n int) *BuilderBuf {
	if 2*n <= builderRoom {
		x := &shortBuilder{}
		x.p, x.n, x.cap = &x.room[0], uint32(n), builderRoom
		return &x.BuilderBuf
	}
	return builderBufOf(make([]byte, n, 2*n))
}

// builderBufOf is the BuilderBuf of a buffer that has room.
func builderBufOf(b []byte) *BuilderBuf {
	return &BuilderBuf{p: unsafe.SliceData(b), n: uint32(len(b)), cap: uint32(min(uint64(cap(b)), math.MaxUint32))}
}

// short reports whether b's text lies behind it.
func (b *BuilderBuf) short() bool {
	return b.cap == builderRoom && b.p == (*byte)(unsafe.Add(unsafe.Pointer(b), unsafe.Offsetof(shortBuilder{}.room)))
}

// Bytes is the text of a buffer just made.
func (b *BuilderBuf) Bytes() []byte { return b.text(b.n) }

// text is the first n bytes, with the room after them.
func (b *BuilderBuf) text(n uint32) []byte { return unsafe.Slice(b.p, b.cap)[:n] }

// AllocExternBuilder allocates a 32-byte KindExternString backed by a mutable
// Go buffer for a JIT loop string builder. While StrFlagBuilding is set,
// Header.Aux32 holds uint32(cap(buf)), Length holds the UTF-16 length, and
// ByteLen holds the live byte length (which native code may advance in place up
// to Aux32). The buffer is pinned in externTable for the lifetime of ref.
func (h *Heap) AllocExternBuilder(b *BuilderBuf, utf16Len uint32, flags uint16) (Ref, error) {
	ref, err := h.AllocImmix(ExternStringSize, KindExternString)
	if err != nil {
		return RefNull, err
	}
	es := (*ExternStringObj)(h.cage.ptrAt(ref))
	buf := b.Bytes()
	es.Aux16 = flags | StrFlagBuilding | StrFlagTailed
	es.Aux32 = uint32(cap(buf))
	es.Length = utf16Len
	es.ByteLen = uint32(len(buf))
	es.Units16 = RefNull
	if cap(buf) > 0 {
		es.DataPtr = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(buf))))
	} else {
		es.DataPtr = 0
	}
	h.AttachExtern(ref, b, uint64(cap(buf)))
	return ref, nil
}

// ExternBuilderBuf returns the backing []byte slice of a KindExternString
// builder sliced to its current ByteLen (with its full capacity preserved).
func (h *Heap) ExternBuilderBuf(ref Ref) ([]byte, bool) {
	ptr := h.cage.ptrAt(ref)
	if (*Header)(ptr).Kind != KindExternString {
		return nil, false
	}
	es := (*ExternStringObj)(ptr)
	b, ok := h.externs.get(es.Extern).(*BuilderBuf)
	if !ok {
		return nil, false
	}
	return b.text(es.ByteLen), true
}

// StringHdr returns a pointer to ref's StringHeader inside the cage.
func (h *Heap) StringHdr(ref Ref) *StringHeader {
	return (*StringHeader)(h.cage.ptrAt(ref))
}

// AllocConsBuilder allocates a KindConsString loop builder whose Left is left
// and whose Right is a fresh KindExternString tail backed by buf, rooting left
// across both allocations.
func (h *Heap) AllocConsBuilder(left Ref, buf *BuilderBuf, xLen uint32, xFlags uint16, sLen, sBytes uint32, sFlags uint16) (Ref, error) {
	tRef, err := h.AllocExternBuilder(buf, xLen, xFlags)
	if err != nil {
		return RefNull, err
	}
	flags := (sFlags & StrFlagStartsLow) | (xFlags & StrFlagEndsHigh) |
		(sFlags & xFlags & StrFlagASCII) | StrFlagBuilding | StrFlagTailed
	bRef, err := h.AllocConsStringFlags(left, tRef, sLen+xLen, sBytes+buf.n, flags)
	return bRef, err
}

// ReplaceExternBuilderBuf swaps the backing []byte slice of a KindExternString
// builder after growth, updating externTable's accounting, DataPtr, Aux32
// (capacity), and ByteLen.
func (h *Heap) ReplaceExternBuilderBuf(ref Ref, newBuf []byte) {
	es := (*ExternStringObj)(h.cage.ptrAt(ref))
	if s := h.externs.slot(es.Extern); s != nil {
		if b := s.Data.(*BuilderBuf); !b.short() {
			*b = *builderBufOf(newBuf)
		} else {
			// The room of a short text goes with its BuilderBuf. One that
			// pointed to newBuf would keep the room for as long as the
			// string lives, and a Go string that reads the room would keep
			// newBuf.
			s.Data = builderBufOf(newBuf)
		}
		if delta := h.externs.updateBytes(s, uint64(cap(newBuf))); delta > 0 {
			h.payloadGrew(ref, uint64(delta))
		}
	}
	es.DataPtr = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(newBuf))))
	es.Aux32 = uint32(cap(newBuf))
	es.ByteLen = uint32(len(newBuf))
}

// AllocExternPrefix allocates a 32-byte KindExternString backed by a mutable
// Go []byte slice whose live text occupies buf[start:], leaving start bytes of
// headroom before DataPtr for backward prepends. While StrFlagBuilding and
// StrFlagPrefix are set, Header.Aux32 holds start (free headroom bytes).
func (h *Heap) AllocExternPrefix(buf []byte, start int, utf16Len uint32, flags uint16) (Ref, error) {
	ref, err := h.AllocImmix(ExternStringSize, KindExternString)
	if err != nil {
		return RefNull, err
	}
	es := (*ExternStringObj)(h.cage.ptrAt(ref))
	es.Aux16 = flags | StrFlagBuilding | StrFlagPrefix
	es.Aux32 = uint32(start)
	es.Length = utf16Len
	es.ByteLen = uint32(len(buf) - start)
	es.Units16 = RefNull
	es.DataPtr = uint64(uintptr(unsafe.Pointer(&buf[start])))
	h.AttachExtern(ref, buf, uint64(cap(buf)))
	return ref, nil
}

// AllocConsPrefix allocates a KindConsString prefix builder whose Left is a
// fresh KindExternString prefix head backed by buf[start:] and whose Right is
// right.
func (h *Heap) AllocConsPrefix(buf []byte, start int, pLen uint32, pFlags uint16, right Ref, sLen, sBytes uint32, sFlags uint16) (Ref, error) {
	hRef, err := h.AllocExternPrefix(buf, start, pLen, pFlags)
	if err != nil {
		return RefNull, err
	}
	flags := (pFlags & StrFlagStartsLow) | (sFlags & StrFlagEndsHigh) |
		(pFlags & sFlags & StrFlagASCII) | StrFlagBuilding | StrFlagPrefix
	return h.AllocConsStringFlags(hRef, right, pLen+sLen, uint32(len(buf)-start)+sBytes, flags)
}

// ExternPrefixBuf returns the backing []byte slice and start offset of a
// KindExternString prefix builder.
func (h *Heap) ExternPrefixBuf(ref Ref) ([]byte, int, bool) {
	ptr := h.cage.ptrAt(ref)
	if (*Header)(ptr).Kind != KindExternString {
		return nil, 0, false
	}
	es := (*ExternStringObj)(ptr)
	b, ok := h.externs.get(es.Extern).([]byte)
	if !ok {
		return nil, 0, false
	}
	start := int(es.Aux32)
	if start < 0 || start+int(es.ByteLen) != len(b) {
		return nil, 0, false
	}
	return b, start, true
}

// PrependExternPrefix copies pView directly into the headroom before DataPtr
// of a KindExternString prefix builder, decrementing Aux32 and advancing
// ByteLen. Caller must ensure uint32(len(pView)) <= Aux32.
func (h *Heap) PrependExternPrefix(ref Ref, pView string) {
	es := (*ExternStringObj)(h.cage.ptrAt(ref))
	n := uint32(len(pView))
	buf, ok := h.externs.get(es.Extern).([]byte)
	if !ok {
		panic("heap: prefix builder missing byte backing")
	}
	start := int(es.Aux32) - int(n)
	copy(buf[start:], pView)
	es.Aux32 = uint32(start)
	es.DataPtr = uint64(uintptr(unsafe.Pointer(&buf[start])))
	es.ByteLen += n
}

// TryPrependPrefixASCII is the fast path for prepending a non-empty
// FlatASCIIString onto an active ASCII prefix builder when headroom suffices.
func (h *Heap) TryPrependPrefixASCII(pRef, sRef Ref, maxLen uint32) bool {
	sPtr := h.cage.ptrAt(sRef)
	sh := (*StringHeader)(sPtr)
	const prefixMask = StrFlagBuilding | StrFlagPrefix
	if sh.Aux16&prefixMask != prefixMask {
		return false
	}
	pPtr := h.cage.ptrAt(pRef)
	ph := (*StringHeader)(pPtr)
	if ph.Kind != KindFlatASCIIString || ph.ByteLen == 0 {
		return false
	}
	pLen := ph.ByteLen
	if uint64(pLen)+uint64(sh.Length) > uint64(maxLen) {
		return false
	}
	hPtr := sPtr
	if sh.Kind == KindConsString {
		left := (*ConsStringObj)(sPtr).Left
		if left == RefNull {
			return false
		}
		hPtr = h.cage.ptrAt(left)
	}
	es := (*ExternStringObj)(hPtr)
	if es.Kind != KindExternString || es.Aux16&StrFlagASCII == 0 || pLen > es.Aux32 {
		return false
	}
	// The head's text begins Aux32 bytes into its buffer, which the head's
	// slot keeps: that many are free before it.
	at := uintptr(es.DataPtr) - uintptr(pLen)
	dst, src := *(*unsafe.Pointer)(unsafe.Pointer(&at)), unsafe.Add(pPtr, StringHdrSize)
	if pLen == 1 {
		*(*byte)(dst) = *(*byte)(src)
	} else {
		copy(unsafe.Slice((*byte)(dst), pLen), unsafe.Slice((*byte)(src), pLen))
	}
	es.DataPtr = uint64(at)
	es.Aux32 -= pLen
	es.ByteLen += pLen
	es.Length += pLen
	if hPtr != sPtr {
		sh.ByteLen += pLen
		sh.Length += pLen
	}
	return true
}

// ReplaceExternPrefixBuf swaps the backing []byte slice of a KindExternString
// prefix builder after growth, updating externTable's accounting, DataPtr,
// Aux32 (headroom start), and ByteLen.
func (h *Heap) ReplaceExternPrefixBuf(ref Ref, newBuf []byte, start int) {
	es := (*ExternStringObj)(h.cage.ptrAt(ref))
	if s := h.externs.slot(es.Extern); s != nil {
		s.Data = newBuf
		if delta := h.externs.updateBytes(s, uint64(cap(newBuf))); delta > 0 {
			h.payloadGrew(ref, uint64(delta))
		}
	}
	es.DataPtr = uint64(uintptr(unsafe.Pointer(&newBuf[start])))
	es.Aux32 = uint32(start)
	es.ByteLen = uint32(len(newBuf) - start)
}

// SetInlineProp stores val into inline slot idx of an Object/Array/Exotic,
// initializing any skipped slots in [Valn, idx) to Undefined so recycled-hole
// bytes are never exposed to the collector, advancing Valn when needed,
// and firing the object write barrier.
func (h *Heap) SetInlineProp(obj Ref, idx uint8, val Value) {
	oh := (*ObjectHeader)(h.cage.ptrAt(obj))
	base := h.cage.ptrAt(oh.Vals)
	if idx > oh.Valn {
		for i := oh.Valn; i < idx; i++ {
			*(*Value)(unsafe.Add(base, uintptr(i)*ValueSize)) = Undefined
		}
	}
	*(*Value)(unsafe.Add(base, uintptr(idx)*ValueSize)) = val
	if idx >= oh.Valn {
		oh.Valn = idx + 1
	}
	if val.IsHeapRef() && oh.Flags&FlagLogged == 0 {
		h.RememberOwner(obj)
	}
}

// SetObjectPropStore switches an Object/Array/Exotic to an out-of-line PropStore,
// storing slot 0's Ref in Vals, setting Valn = 255, and firing the object barrier.
// Nothing else moves an object's values out of it, and the flag that they lie in it goes
// first.
func (h *Heap) SetObjectPropStore(obj Ref, propStore Ref) {
	oh := h.ObjectHeader(obj)
	oh.Aux16 &^= ObjFlagInlineProps
	oh.Vals = h.cage.refOf(h.cage.addrOf(propStore) + ValueArrayHdrSize)
	oh.Valn = 255
	h.ObjectBarrier(obj)
}

// TruncateValueArray shrinks a non-shared ValueArray's InitLen to newLen,
// clearing [newLen, oldLen) so no dead references remain past InitLen.
func (h *Heap) TruncateValueArray(store Ref, newLen uint32) {
	va := h.ValueArrayHeader(store)
	if va.IsShared() {
		panic("heap: TruncateValueArray called on shared ValueArray")
	}
	if newLen >= va.InitLen {
		return
	}
	for i := newLen; i < va.InitLen; i++ {
		*h.ValueArraySlotPtr(store, i) = Undefined
	}
	va.InitLen = newLen
}

// AttachExtern binds Go payload data to an Exotic/ExternString owner object,
// charging extBytes to GoExternalBytes and listing the owner in oldExterns or
// youngExterns by its current markColor.
// The payload is made by now, so the charge refuses nothing: past the
// nursery's size a collection is due.
func (h *Heap) AttachExtern(owner Ref, data any, extBytes uint64) {
	hdr := h.Header(owner)
	h.setExtern(owner, hdr, h.externs.alloc(owner, data, extBytes))
	if h.isLiveHeader(hdr) {
		// An old owner's payload may hold what is young.
		h.oldExterns = append(h.oldExterns, owner)
		h.ObjectBarrier(owner)
	} else {
		h.youngExterns = append(h.youngExterns, youngExtern{owner, h.goStack.pagesOf(data)})
	}
	h.payloadGrew(owner, extBytes)
}

// tellHeld tells the pace of Go's collector what the heap has of the system's
// memory: its blocks that have been used and its large objects. A heap that is
// dropped gives it back once Go's collector has found it dead. And what it has taken
// that the process may run out of before: its addresses where these have 32 bits, but
// for what aligns a chunk; what is committed where the system sets as much aside,
// touched or not (commitCounts).
func (h *Heap) tellHeld() {
	h.cage.settleWarm()
	c := h.cage
	n := uint64(0)
	if !goMemory {
		n = c.committedBytes - c.stackBytes - uint64(h.unmadeBlocks()+c.givenBlocks)*BlockSize
	}
	taken := n
	switch {
	case goMemory:
	case is64Bit == 0:
		taken = c.committedBytes - c.stackBytes + c.stackSpace
	case commitCounts:
		taken = c.committedBytes
	}
	h.goPace.Holds(n, taken)
	if gopace.OverLimit() {
		h.noteOver()
	}
}

// Entered tells that a host's call into the heap's runtime begins: what the
// heap comes to hold until Left is held by someone.
func (h *Heap) Entered() {
	h.called = true
	if h.hostRoots.behind {
		h.hostRoots.enteredAt = h.madeAll()
	}
	h.goPace.Entered()
}

// Making tells that the heap's runtime is being made, which the host waits for: what the heap
// comes to hold until Left is held by someone. No call of the host's has begun (CalledSince).
func (h *Heap) Making() { h.goPace.Entered() }

// Left is Entered's end, and Making's.
func (h *Heap) Left() { h.goPace.Left() }

// externGrew counts n more bytes of a payload as allocation, for the triggers.
// They count twice towards the next minor collection: a payload that it lets go
// of stays where it is, on Go's heap, until Go's collector has run too, which
// lets as much again be allocated beside it first. A script that makes closures,
// 200 bytes of Go's heap to 48 here, had taken four fifths of its memory there.
func (h *Heap) externGrew(n uint64) {
	h.allocSinceMinor += 2 * n
	h.externAllocated += n
	if h.gcDue || h.allocSinceMinor >= h.minorTrigger {
		h.externGrewDue()
	}
}

// payloadGrew is externGrew for a payload of owner's own, which a profile is
// told of: not what records keep, nor what the functions of a template share,
// which no object has to itself.
func (h *Heap) payloadGrew(owner Ref, n uint64) {
	h.allocSinceMinor += 2 * n
	h.externAllocated += n
	if h.gcDue || h.allocSinceMinor >= h.payloadsAt {
		h.payloadMade(owner, n)
	}
}

// payloadMade is payloadGrew where a collection may be due, or a profile is
// under way.
//
//go:noinline
func (h *Heap) payloadMade(owner Ref, n uint64) {
	if h.profiles != nil {
		h.profilePayload(owner, n)
	}
	h.externGrewDue()
}

// externGrewDue is externGrew where a collection may be due.
func (h *Heap) externGrewDue() {
	if h.gcDue || h.minorTrigger > 0 && h.allocSinceMinor >= h.trigger() {
		h.setDue()
	}
}

// ObjResizeExtern charges obj for a payload that has come to hold n bytes.
func (h *Heap) ObjResizeExtern(obj Ref, n uint64) {
	hdr := h.Header(obj)
	s := h.externOf(obj, hdr)
	if s == nil {
		return
	}
	if delta := h.externs.updateBytes(s, n); delta > 0 {
		h.payloadGrew(obj, uint64(delta))
	} else if delta < 0 && h.profiles != nil {
		h.profileShrunk(obj, n)
	}
}

// TotalAllocatedBytes returns cumulative bytes allocated on h (bump + LOS)
// since creation, including un-reconciled bump cursor progress.
func (h *Heap) TotalAllocatedBytes() uint64 {
	total := h.totalAllocated
	if h.cursor > h.cursorAtReconcile {
		total += uint64(h.cursor - h.cursorAtReconcile)
	}
	return total
}

// GCCycles returns the cumulative count of minor and major engine-heap
// collections completed on h.
func (h *Heap) GCCycles() uint64 {
	return h.stats.MinorGCs + h.stats.MajorGCs
}

// MemoryStats returns a snapshot of the heap's disjoint memory statistics.
func (h *Heap) MemoryStats() MemoryStats {
	h.reconcileConsumed()
	s := h.stats
	s.LastMajorLiveBytes = h.lastMajorLiveBytes
	s.OccupiedLineBytes = h.occupiedLineBytes
	s.SmallAllocatedSinceGC = h.smallAllocSinceGC
	s.LargeObjectBytes = h.largeObjectBytes
	s.CommittedHeapBytes = h.cage.committedBytes - uint64(h.cage.givenBlocks)*BlockSize
	s.ReservedAddressBytes = h.cage.reservedSize
	s.GoExternalBytes = h.externs.goBytes
	s.RecordBytes = h.recordBytes
	s.RecordSideBytes = h.recordSide
	s.CollectorListBytes = h.listBytes()
	s.CollectorMetaBytes = s.CollectorListBytes + uint64(h.externs.size())
	s.HostRootGoGCs, s.HostRootsGiven = h.hostRootGoGCs.Load(), h.hostRoots.given
	return s
}

// ResetStats zeroes cumulative GC counts, pause maxima, and traced-byte totals
// (used after replaying benchmark Setup so timed metrics measure only Run).
func (h *Heap) ResetStats() {
	h.reconcileConsumed()
	h.stats.MinorGCs = 0
	h.stats.MajorGCs = 0
	h.stats.MinorSurvivorBytes = 0
	h.stats.CardsScanned = 0
}

func (h *Heap) isLiveHeader(hdr *Header) bool {
	c := hdr.Flags & ColorMask
	return c == h.liveColor || c == ColorImmortal || c == h.alsoLive
}

// IsLive reports whether ref is alive under the current live color.
func (h *Heap) IsLive(ref Ref) bool {
	if ref == RefNull {
		return false
	}
	return h.isLiveHeader(h.Header(ref))
}

// IsYoung reports whether ref is an object made since the last collection,
// which the next minor one frees unless something reaches it. What it frees
// is young, and what it leaves is not.
func (h *Heap) IsYoung(ref Ref) bool {
	return h.Header(ref).Flags&ColorMask == ColorYoung
}

// isLiveMajor reports whether ref was marked live during the current major
// collection. In addition to matching h.liveColor, non-LOS non-immortal
// objects must lie on a marked Immix line so a stale header left on a retained
// line from two major cycles ago can never appear live before sweepLines
// reclaims or poisons its unmarked line.
func (h *Heap) isLiveMajor(ref Ref) bool {
	if ref == RefNull {
		return false
	}
	hdr := h.Header(ref)
	c := hdr.Flags & ColorMask
	if c == ColorImmortal {
		return true
	}
	if c != h.liveColor {
		return false
	}
	if hdr.IsLarge() {
		return true
	}
	addr := h.cage.addrOf(ref)
	off := addr & BlockMask
	blkHdr := (*blockHeader)(unsafe.Add(h.cage.ptrAt(ref), -int(off)))
	return blkHdr.lineMarks[off>>LineShift] != 0
}

// IsCommittedImmix reports whether ref points into a committed Immix chunk of h,
// making it safe to inspect Header(ref) even when ref comes from a weak slot
// whose backing block or chunk may have been decommitted after collection.
func (h *Heap) IsCommittedImmix(ref Ref) bool {
	if ref == RefNull || h == nil || h.closed {
		return false
	}
	if is64Bit == 1 {
		off := uint64(ref) << refShift
		if off < h.cage.first || off >= h.cage.chunkNext {
			return false
		}
		for _, ch := range h.cage.chunks {
			if ch.committed && off >= ch.off && off < ch.off+ChunkSize {
				return true
			}
		}
		return false
	}
	addr := h.cage.addrOf(ref)
	for _, ch := range h.cage.chunks {
		if ch.committed && addr >= ch.base && addr < ch.base+ChunkSize {
			return true
		}
	}
	return false
}
