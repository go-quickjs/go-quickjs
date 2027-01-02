package heap

import (
	"fmt"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/spanclock"
)

// A major collection in steps (Config.Steps): its mark is spread over the minor
// collections that come while it is open, a few milliseconds after each. What is
// left once its list is empty is done at once, after a minor collection too.
//
// While a mark is open the old objects are of two colors: those it has reached,
// and the others, which keep the color they had. A minor collection takes both
// for alive (alsoLive). Most of what it keeps counts as reached (promoted.go); the
// rest it gives the second color, and the mark comes to it by its owner. Each has line marks of its own, two bits of a line's byte: a
// minor collection sweeps by the first, and the last step by the second.
//
// A step runs right after a minor collection, so that nothing is young then, and
// nothing remembered. The mark hears of a store into an object it has been
// through by the barrier the minor collections have: it tells of every old
// object written since the last one, and of a large array which cards. Each
// minor collection hands that on before it forgets it (handOn), and also what is
// on the lists that it reads as roots, whose holders are written with no word to
// anyone; the references are handed on and not the holders, since the tracers of
// such lists visit what is in a holder, and not the holder. What is overwritten
// needs none: a reference the mark misses by it is in the object it was stored
// in, on the stack, or dead.
//
// Go's side: a record that is touched comes back on the list if the mark had
// been at it, and one that is made while the mark is open is born so. An atom
// made then, or a traced reference, is alive too; what is written into something
// old is found with what it was written into, as a layout is. What a template's
// caches and code are given the runtime lists itself, for the last step
// (TraceFilled). One thing changes with no word, and is read again by that: the
// graphs of WebAssembly's objects (Visitor.WalksFrom).
type stepMark struct {
	on        bool
	hold      bool // the minor collection under way makes no step
	ahead     bool // the look ahead is done (lookAhead)
	lookTable int  // where it is: a table of lookedTables, and the record in it
	lookAt    int
	lookPart  bool // it is at the runtime's own (LookPart)
	// lookExtern is where it is in oldExterns, and externs are the places there of
	// the payloads' owners that the mark had not reached.
	lookExtern int
	externs    []int32
	// kept is what minor collections have kept since the roots were read last that
	// does not count as reached, and anew how many times they were read again for that once the look was done.
	kept       uint64
	anew       int
	late       int  // how many times the stack was read for the last step's sake (stepStack)
	looking    bool // the look ahead has begun, and the roots are not read again before the last step
	ready      bool // the last step comes after the next minor collection
	rounds     int  // how often the roots have been read since the list was empty
	work       []Ref
	records    []recordRef
	ephemerons []Ref
	large      []arrayScan      // the large arrays under way
	tables     []arrayScan      // the tables of weak keys that the round under way has not read
	settled    map[Ref][]uint64 // by card, the pairs of a table that need no other look (scanPairs)
	walks      []Payload        // where walks began that the last step makes again (WalksFrom)
	// promoted are the bytes the minor collection under way kept that count as
	// reached (promoted.go), and grown those before it since the mark was opened.
	promoted, grown uint64
	// told is what was noted last, by the low bits of the reference: much of what a
	// program makes refers to the same few old objects, its constants, and what the
	// mark was given once is reached until its end.
	told   [toldRefs]Ref
	noted  []Ref    // what the minor collection under way found by lists that are read as roots, or in what counts as reached
	starts []uint64 // where the objects reached begin (goStack.starts)

	liveBytes, liveCount uint64
	payloads             uint64        // Visitor's
	beforeYoung          reach         // what had been as the host's youngest values were to come (markYoung)
	youngDue             bool          // they are to
	onYoung              bool          // the lists have what those led to, and nothing after it
	toldOf               uint32        // which were not among those as the roots were last read (hostRootTable.known)
	from, onGo           uint64        // inUse and onGo as it was opened
	freedOld             uint64        // and how many of the host's older values had been let go of,
	older                int           // how many it read (markHostRoots), and
	freedBytes           uint64        // what those let go of since have by themselves (bytesOf)
	quiet, forGo         bool          // it was opened for Polled, or for a cycle of Go's that has run
	cycled               bool          // a cycle of Go's has run since the last step, and the end is waited for on its account
	goCycles, goWas      uint64        // the cycles Go's had ended as it was opened, and what Go's heap had then at most (goGrew)
	began, ended         time.Duration // the last minor collection with a step after it, by stepNow
	took                 time.Duration // and how long the two took
	noOf                 time.Duration // ended, as stepDue last said no by the clock
	noTurn               uint32        // and the turn that was in (Heap.turns)
	calls                uint32        // of the host's that ended while one was open (DueAtEnd)
	spent                time.Duration // in steps, which marked
	again                time.Duration // of spent, in reading roots and the stack once more, which a mark at a stroke does not
	before, round        time.Duration // spent once the roots were last read, and what marking took in the round before that
	pace                 stepPace
	alloc                uint64 // what has been allocated since it was opened
	minors               int    // since it was opened, or, while none is, since the last
	stats                StepStats
	checking             time.Duration // in checks of the heap, all told (stepNow)
	markCost, sweepCost  float64       // what the last major collections took, ns a byte (noteCosts)
	last                 bool          // the last one was marked in steps
	idle                 bool          // in CollectIdle, which marks in steps whatever Config says
	byIdle               bool          // the open mark is CollectIdle's
	taken                bool          // CollectIdle took it over from a script
	looks                int           // the steps after which checkStep was due
	known                *refSet       // while checkSteps marks once more: what the steps kept
}

// StepMode says how major collections mark in steps.
type StepMode struct {
	On bool
	// Small has small heaps mark in steps too (stepsWorth).
	Small bool
	// Nursery, if set, is how many KB a script allocates between two minor
	// collections at first, in place of MinorTrigger: a test that allocates
	// little has marks opened by its own collections, with none forced.
	Nursery int32
	// For a test: a mark is opened at every Every-th minor collection, whatever
	// the heap has grown by; a step scans about so many objects; and the mark is
	// held open over so many minor collections at least.
	Every, Objects, Hold int
}

// StepStats counts what the marks in steps did.
type StepStats struct {
	Opened, Finished, Steps, Hurried uint64
	Over                             uint64 // steps with the allowance overrun
	// Looked counts the records that looks ahead went through, and Passed those
	// of them that the last steps passed by as clean, of Swept and Passed that
	// lived (lookAhead).
	Looked, Passed, Swept uint64
}

// arrayScan is a large array that is scanned a part at a time, from at on.
type arrayScan struct {
	ref Ref
	at  uint32
}

const (
	// stepLargeArray is the most slots an array is scanned of at once in a step.
	stepLargeArray = 4096
	// stepObjects is how many objects a step scans between two looks at the clock.
	stepObjects = 512
	// stepRecord is how many objects a record is taken for there.
	stepRecord = 8
	// stepsUnknown is the least a heap has in use to be marked in steps that has
	// had no major collection, which would tell how long one takes.
	stepsUnknown = 6 << 20
	// stepsLeast is the least a heap has in use, slow as its collections may be,
	// to be marked in steps where nothing but time or Go's collector asks for it: a
	// host that has Go collect finds what it dropped gone at its next call.
	stepsLeast = 2 << 20
	// stepShort is how long marking what a round of the roots found may take that
	// the last step is to follow, and stepRounds how many rounds there are at the
	// most. Reading the roots does not count: the last step does it once more
	// however little a round finds, and in a large program it takes longer.
	stepShort = time.Millisecond
	// stepFresh is how much new data the last step may have to mark: about as much as
	// takes a millisecond.
	stepFresh  = 1 << 20
	stepRounds = 8
	// stepLooks is how many steps are looked at (checkStep) before the looks
	// grow rare.
	stepLooks = 500
	// stepsHeld is how many times as long as Hold a test's mark is open at most.
	stepsHeld = 20
)

// toldRefs is how many of the last noted are known (stepMark.told).
const toldRefs = 256

// lineReached is the bit of a line's mark that says that the open mark came to
// an object on it.
const lineReached = 2

// otherColor turns the color of the old into the other one.
const otherColor = ColorOldA ^ ColorOldB

// Steps are the counts of the marks in steps.
func (h *Heap) Steps() StepStats { return h.steps.stats }

// inSteps reports whether the next major collection that comes due may be marked
// in steps, and is worth it.
func (h *Heap) inSteps() bool { return h.inStepsAfter(0) }

// inStepsAfter is inSteps in a pause that a minor collection has begun, which took
// minor.
func (h *Heap) inStepsAfter(minor time.Duration) bool {
	return (h.cfg.Steps.On || h.steps.idle) && !h.cage.spent && !h.nearLimit && !h.givingBack && h.stepsWorth(minor)
}

// stepsWorth reports whether a stroke would take longer, with the minor
// collection before it, than a step may in a small heap. A mark in steps costs
// more than one at a stroke: a smaller nursery while it is open, rounds of the
// roots, a look ahead, and what dies behind it. How long a stroke would take goes
// by what the last major collections took a byte, those of this heap: one of many
// templates and layouts takes several times as long as one of large arrays. All
// that is in use is taken for alive. After a mark in steps a stroke has to take a
// quarter less, so that a heap about as large as that does not go back and forth.
func (h *Heap) stepsWorth(minor time.Duration) bool {
	m := &h.steps
	if m.on || h.cfg.Steps.Every != 0 || h.cfg.Steps.Small {
		return true
	}
	if h.stats.MajorGCs == 0 {
		return h.inUse() >= stepsUnknown
	}
	most := stepCapSmall
	if m.last {
		most -= most / 4
	}
	return minor+h.stroke() > most
}

// stroke is how long a major collection at a stroke is thought to take now.
func (h *Heap) stroke() time.Duration {
	return time.Duration((h.steps.markCost + h.steps.sweepCost) * float64(h.inUse()))
}

// noteCosts notes what a major collection took: marking what it left in use, in
// all, and the rest of it, in a heap that had was in use. One that took unusually
// long, for the machine had other work, counts for half and is soon forgotten.
func (m *stepMark) noteCosts(marked, rest time.Duration, was, left uint64, first bool) {
	mark, sweep := float64(marked)/float64(max(left, 1<<16)), float64(rest)/float64(max(was, 1<<16))
	if !first {
		mark, sweep = (m.markCost+mark)/2, (m.sweepCost+sweep)/2
	}
	m.markCost, m.sweepCost = mark, sweep
}

// stepsTest reports whether a test wants a mark opened (StepMode).
func (h *Heap) stepsTest() bool {
	if h.cfg.Steps.Every == 0 {
		return false
	}
	h.steps.minors++
	return h.steps.minors >= h.cfg.Steps.Every
}

// flipColor makes every object that is not immortal one no mark has reached.
func (h *Heap) flipColor() {
	h.liveColor ^= otherColor
	h.alsoLive = h.liveColor
}

// beginStep has the heap mark for the open mark: with its color, lines and
// lists. endStep gives the minor collections theirs back.
func (h *Heap) beginStep() {
	m, s := &h.steps, &h.goStack
	h.flipColor()
	h.lineMark = lineReached | 1
	h.recordMajorActive = true
	h.stepLists()
	if s.on {
		h.roomForStarts()
		s.before, s.starts, s.ready = s.starts, m.starts, false
	}
}

func (h *Heap) endStep(v *Visitor) {
	m, s := &h.steps, &h.goStack
	m.liveBytes += v.liveBytes
	m.liveCount += v.liveCount
	m.payloads += v.payloads
	h.stepLists()
	h.liveColor ^= otherColor // alsoLive stays what is reached
	h.lineMark = 1
	h.recordMajorActive = false
	if s.on {
		s.starts, s.before, s.ready = s.before, nil, false
	}
}

func (h *Heap) stepLists() {
	m := &h.steps
	h.worklist, m.work = m.work, h.worklist
	h.recordWorklist, m.records = m.records, h.recordWorklist
	h.ephemerons, m.ephemerons = m.ephemerons, h.ephemerons
}

// openMark begins a mark in steps, right after a minor collection.
func (h *Heap) openMark() {
	m := &h.steps
	if m.on {
		panic("heap: a mark is opened while one is open, whose list would be lost")
	}
	if (h.poisons() || h.cage.fences != nil) && (h.curBlock != nil || len(h.usedSinceGCBlocks)+len(h.youngLOS) != 0) {
		// The minor collection after it would free young objects the mark has met,
		// with the memory of live ones among them.
		panic("heap: a mark is opened while something is young")
	}
	m.stats.Opened++
	m.on, m.looking, m.ahead, m.ready, m.rounds, m.minors = true, false, false, false, 0, 0
	h.wait()
	m.before, m.round, m.again, m.alloc = 0, 0, 0, 0
	m.lookTable, m.lookAt, m.lookPart, m.lookExtern, m.externs = 0, 0, false, 0, m.externs[:0]
	m.kept, m.anew, m.late, m.promoted, m.grown = 0, 0, 0, 0, 0
	m.quiet, m.forGo, m.cycled, m.byIdle, m.taken = false, false, false, m.idle, false
	m.took, m.noOf = 0, -1 // and a step is due at the next turn
	m.goCycles, _, m.goWas = gopace.Now()
	m.liveBytes, m.liveCount, m.payloads, m.spent, m.from, m.onGo = 0, 0, 0, 0, h.inUse(), h.onGo()
	// Of what the heap has grown by since the last major collection half is
	// thought to be alive.
	last := h.lastInUse()
	m.pace = newStepPace(h.lastMajorLiveBytes+(max(m.from, last)-last)/2, last, m.from)
	// A quarter of the nursery: four times the steps for what is allocated
	// meanwhile, with a shorter minor collection before each.
	h.minorTrigger = min(h.minorTrigger, h.cfg.MinorTrigger/4)
	if h.profiles == nil {
		h.payloadsAt = h.minorTrigger
	}
	m.work, m.records, m.ephemerons, m.large, m.tables = m.work[:0], m.records[:0], m.ephemerons[:0], m.large[:0], m.tables[:0]
	m.settled = nil
	clear(m.walks)
	m.walks = m.walks[:0]
	clear(m.starts)
	clear(m.told[:])
	h.nextRecordMark()
	h.beginTracedRefsMajor()
	if h.OnMajorStart != nil {
		h.OnMajorStart()
	}
	h.youngWait, m.youngDue, m.onYoung, h.hostRoots.young = true, true, false, reach{}
	m.freedOld, m.freedBytes, m.older = h.hostRoots.freedOld, 0, 0
	h.hostRoots.foundRead = h.hostRoots.found
	h.stepRoots() // which lets go of none
}

// firstStep makes the first step in the pause that the mark was opened in, where
// that has time left. Whoever holds the steps back (openedFor) has yet to say what
// the mark is for, which its end goes by.
func (h *Heap) firstStep() {
	m := &h.steps
	if m.hold || h.cfg.Steps.Every != 0 {
		return
	}
	if left := m.pace.cap - (h.stepNow() - m.began); left >= stepLeast && h.stepOn(left) {
		h.lastStep()
	}
	m.ended = h.stepNow()
	m.took = m.ended - m.began
}

// stepRoots puts what is alive by itself on the open mark's list, and at the end
// also what the goroutine's stack may refer to, and what lives with a weak key.
func (h *Heap) stepRoots() {
	start := h.stepNow()
	h.steps.kept = 0
	h.busy = true
	h.beginStep()
	v := &Visitor{h: h, isMajor: true, stepping: true}
	h.markRoots(v)
	if h.steps.rounds != 0 {
		h.scanGoStack(v)
		h.scanOwners(v, h.isLiveMajor)
		h.steps.tables = h.steps.tables[:0]
		for _, tbl := range h.ephemerons {
			h.steps.tables = append(h.steps.tables, arrayScan{ref: tbl})
		}
	}
	h.stepLoose(v)
	h.endStep(v)
	h.busy = false
	took := h.stepNow() - start
	if h.steps.spent += took; h.steps.rounds+h.steps.anew != 0 {
		h.steps.again += took
	}
}

// markRoots visits what is alive by itself, but for what the goroutine's stack
// has.
func (h *Heap) markRoots(v *Visitor) {
	for _, st := range h.stacks {
		st.prepareAndTrace(v, true)
	}
	h.prepareAndTraceHandles(v, true)
	h.steps.toldOf = h.hostRoots.known
	h.markHostRoots(v)
	if h.TraceRoots != nil {
		h.TraceRoots(v)
	}
}

// noteRoot is that a minor collection found ref by what it reads as roots.
func (h *Heap) noteRoot(ref Ref) {
	if c := h.Header(ref).Color(); c != h.alsoLive && c != ColorImmortal {
		h.steps.noted = append(h.steps.noted, ref)
	}
}

// handOn gives the open mark what a minor collection was told of and is about
// to forget: the old objects that were written, if the mark has reached them, of
// a large array the cards, and the records that were touched, if it has been at
// them; and what the minor collection found by its own lists. What the mark has
// not come to it will look at later, as it is then.
func (h *Heap) handOn() {
	m := &h.steps
	h.beginStep()
	v := &Visitor{h: h, isMajor: true, stepping: true}
	for _, owner := range h.remSet {
		hdr := h.Header(owner)
		if hdr.Color() != h.liveColor {
			if store := h.propStoreOf(owner); store != RefNull && h.IsLive(store) {
				// The stack's, by itself: the write may have been into it.
				h.worklist = append(h.worklist, store)
			}
			continue
		}
		switch {
		case hdr.Kind == KindEphemeronTable:
			h.unsettle(owner)
		case (hdr.Kind == KindValueArray || hdr.Kind == KindPropStore) && hdr.IsCarded():
			h.scanCardedValueArray(owner, v)
		case hdr.HasExtern():
			v.handing = true
			h.scan(owner, v)
			v.handing = false
		default:
			if s := h.externOf(owner, hdr); s != nil {
				// It is gone through again. Below zero v's wraps, and is right again in the sum.
				v.payloads -= s.bytes
			}
			h.worklist = append(h.worklist, owner)
		}
	}
	for _, rr := range h.touchedRecords {
		if s := &h.records[rr.table].slots[rr.id]; s.inUse && s.mark == h.recordMarkGen {
			h.recordWorklist = append(h.recordWorklist, rr)
		}
	}
	h.takeNoted(v)
	m.liveBytes += m.promoted
	m.grown += m.promoted
	m.promoted = 0
	h.stepLoose(v)
	h.endStep(v)
}

// propStoreOf is the store the object ref has its properties in, if that is not
// the object itself.
func (h *Heap) propStoreOf(ref Ref) Ref {
	if h.Header(ref).Kind >= KindValueArray {
		return RefNull
	}
	vals := (*ObjectHeader)(h.cage.ptrAt(ref)).Vals
	if vals == RefNull {
		return RefNull
	}
	at, obj := h.cage.addrOf(vals), h.cage.addrOf(ref)
	if at >= obj && at < obj+uintptr(h.AllocSize(ref)) {
		return RefNull
	}
	return h.cage.refOf(at - ValueArrayHdrSize)
}

// stepLoose is visitLoose for a step, which goes on from there at the next: what
// a generator that rests has saved is such, and it is not read again.
func (h *Heap) stepLoose(v *Visitor) {
	if len(h.loose) == 0 {
		return
	}
	h.scanReady(true)
	for _, ref := range h.loose {
		if !h.markedAt(ref) && h.beginsAt(ref, true) && !h.IsLive(ref) {
			h.visit(ref, v)
		}
	}
	h.loose = h.loose[:0]
}

// marksLeft reports whether the open mark has anything on its lists.
func (m *stepMark) marksLeft() bool {
	return len(m.work)+len(m.records)+len(m.large)+len(m.tables) != 0
}

// step marks for about as long as it is given, or, in a test, as many objects.
func (h *Heap) step(most time.Duration) {
	if h.cage.fences != nil {
		defer h.explainFaults()()
	}
	m := &h.steps
	m.stats.Steps++
	start := h.stepNow()
	h.busy = true
	h.beginStep()
	v := &Visitor{h: h, isMajor: true, stepping: true}
	test := h.cfg.Steps.Objects
	did := 0 // since the last look at the clock
	for left := test; ; {
		if test == 0 {
			if len(h.worklist)+len(h.recordWorklist) == 0 {
				did = stepObjects // a large array's part
			}
			did += h.stepSome(v, stepObjects-min(did, stepObjects-1)) + stepRecord
		} else {
			left -= h.stepSome(v, left)
		}
		if len(h.worklist)+len(h.recordWorklist)+len(m.large)+len(m.tables) == 0 || test != 0 && left <= 0 {
			break
		}
		if test == 0 && did >= stepObjects {
			if did = 0; h.stepNow()-start >= most {
				break
			}
		}
	}
	h.stepLoose(v)
	h.endStep(v)
	h.busy = false
	m.spent += h.stepNow() - start
	if h.lists() {
		// Each look is over the whole heap: a long run has ever fewer.
		if m.looks++; m.looks < 2*stepLooks || m.looks%(m.looks/stepLooks) == 0 {
			defer h.notCounted(h.spanNow())
			h.checkStep()
		}
	}
}

// stepSome scans about n objects, or a record, or a part of a large array, and
// reports how many it was.
func (h *Heap) stepSome(v *Visitor, n int) int {
	m := &h.steps
	switch {
	case len(h.worklist) != 0:
		v.budget = n + 1
		h.drainSome(v)
		return max(n+1-v.budget, 1)
	case len(h.recordWorklist) != 0:
		at := len(h.recordWorklist) - 1
		rr := h.recordWorklist[at]
		h.recordWorklist = h.recordWorklist[:at]
		if s := &h.records[rr.table].slots[rr.id]; s.inUse && s.rec != nil {
			s.rec.TraceRecord(v)
		}
	case len(m.large) != 0:
		at := len(m.large) - 1
		a := &m.large[at]
		ref, from := a.ref, a.at
		a.at += stepLargeArray
		va := h.ValueArrayHeader(ref)
		to := min(from+stepLargeArray, va.InitLen)
		if to == va.InitLen {
			m.large = m.large[:at]
		}
		base := unsafe.Add(h.cage.ptrAt(ref), ValueArrayHdrSize)
		for i := from; i < to; i++ {
			val := *(*Value)(unsafe.Add(base, uintptr(i)*ValueSize))
			if val.IsNumber() {
				i += uint32(numbersFrom(unsafe.Add(base, uintptr(i+1)*ValueSize), int(to-i-1)))
				continue
			}
			v.VisitValue(val)
		}
	case len(m.tables) != 0:
		at := len(m.tables) - 1
		t := &m.tables[at]
		ref, from := t.ref, t.at
		if t.at += stepLargeArray; t.at >= h.ValueArrayHeader(ref).InitLen {
			m.tables = m.tables[:at]
		}
		h.scanPairs(ref, v, from, from+stepLargeArray)
	}
	return 1
}

// scanPairs looks at the slots from from up to to, whole cards of the table tbl
// of weak keys, and visits the value of each key that the open mark has reached;
// it reports whether it visited any. A card whose keys are all reached is
// settled, and passed over from then on, until it is written (unsettle): what is
// reached stays so for as long as the mark is open.
func (h *Heap) scanPairs(tbl Ref, v *Visitor, from, to uint32) bool {
	m := &h.steps
	n := h.ValueArrayHeader(tbl).InitLen &^ 1
	settled := m.settled[tbl]
	if len(settled) < int((n+64*CardSlots-1)/(64*CardSlots)) {
		if m.settled == nil {
			m.settled = map[Ref][]uint64{}
		}
		settled = append(settled, make([]uint64, int((n+64*CardSlots-1)/(64*CardSlots))-len(settled))...)
		m.settled[tbl] = settled
	}
	base := unsafe.Add(h.cage.ptrAt(tbl), ValueArrayHdrSize)
	progressed, waits := false, h.waiting.on
	for start := from; start < min(to, n); start += CardSlots {
		card := start >> CardShift
		if settled[card/64]&(1<<(card%64)) != 0 {
			continue
		}
		all := true
		h.waiting.looked += uint64(min(CardSlots, n-start) / 2)
		for slot := start; slot < min(start+CardSlots, n); slot += 2 {
			k := *(*Value)(unsafe.Add(base, uintptr(slot)*ValueSize))
			if !k.IsHeapRef() {
				continue
			}
			if !h.isLiveMajor(k.Ref()) {
				all = false
				if waits {
					if val := *(*Value)(unsafe.Add(base, uintptr(slot+1)*ValueSize)); val.IsHeapRef() && !h.isLiveMajor(val.Ref()) {
						h.waiting.add(k.Ref(), val)
					}
				}
				continue
			}
			if val := *(*Value)(unsafe.Add(base, uintptr(slot+1)*ValueSize)); val.IsHeapRef() && !h.isLiveMajor(val.Ref()) {
				v.VisitRef(val.Ref())
				progressed = true
			}
		}
		if all && start+CardSlots <= n {
			settled[card/64] |= 1 << (card % 64)
		}
	}
	return progressed
}

// unsettle has the cards of tbl that were written since the last minor
// collection be looked at again.
func (h *Heap) unsettle(tbl Ref) {
	settled := h.steps.settled[tbl]
	if settled == nil {
		return
	}
	va := h.ValueArrayHeader(tbl)
	if !va.IsCarded() {
		clear(settled)
		return
	}
	for i, b := range h.cardBytes(tbl, va.AllocCap) {
		if i/8 < len(settled) {
			settled[i/8] &^= uint64(b) << (i % 8 * 8)
		}
	}
}

// afterMinor is the open mark's part of a safepoint, after its minor
// collection: a step, as long as stepPace says, or the last, once there is
// nothing on the lists. Where the heap has grown by half since the mark was
// opened, the cage's reserve is open, or the process comes near its memory limit,
// the rest is done at once.
func (h *Heap) afterMinor() {
	m := &h.steps
	m.minors++
	if test := h.cfg.Steps; test.Every != 0 {
		// A script that makes more than a step looks at would have it open for good.
		if done := h.stepOn(0); done && m.minors >= test.Hold || m.minors >= stepsHeld*test.Hold {
			h.lastStep()
		}
		return
	}
	if m.grewBy(h.inUse()) >= max(m.from/2, 32<<20) || m.goGrew() || h.cage.spent || h.nearLimit {
		m.stats.Hurried++
		h.lastStep()
		return
	}
	if m.pace.behind(m.alloc) {
		m.stats.Over++
		// More steps, and none longer: half as much is allocated before each.
		h.minorTrigger = min(h.minorTrigger, h.cfg.MinorTrigger/8)
		h.reconcileLimit()
	}
	minor := h.stepNow() - m.began
	most := m.pace.step(m.alloc, m.liveBytes-m.grown, m.spent, minor)
	if m.cycled {
		m.cycled, most = false, max(most, m.pace.afterCycle(minor))
	}
	if h.stepOn(most) {
		h.lastStep()
	}
	m.ended = h.stepNow()
	m.took = m.ended - m.began
}

// grewBy is by how much the heap, with was in use now, has grown since the mark
// was opened.
func (m *stepMark) grewBy(was uint64) uint64 { return was - min(was, m.from) }

// diedBehind is how much of what a mark in steps left in use, now, is thought to
// have died behind it, which kept it: the heap, with was in use before the sweep,
// is not found to have been without that. When the next collection is due goes by
// what would be left without.
//
// About as much has died as came to be old meanwhile, where the program's own data
// stay as large as they are, but not where it loads: up to an eighth of the heap is
// taken for that whatever the program does. More is where as much of what had come
// before, since the collection that left last, was found dead, but for a quarter of
// the heap, which may count as alive: a collection for each bit of it would mark all
// that lives again, and one in steps costs more than one at a stroke. A mark that the
// program outran keeps half of what is in use that way: all taken for alive, that put
// the next one off until as much again had come, and the heap came to twenty times
// what lived.
//
// With the quarter it settles. Let a collection count R of what it leaves, with L
// alive. The next is due at 3R at the most (dueAt), its mark ends at half as much
// again, and what came meanwhile, 1.5R, may all be dead and kept: L+1.5R are left, of
// which L and a quarter count, so that R comes to 2L, and the heap to 4.5R = 9L
// (TestOutrunMarksSettle).
func (m *stepMark) diedBehind(was, last, now uint64) uint64 {
	grew := m.grewBy(was)
	behind := min(grew, now/8)
	if came, died := m.from-min(m.from, last), was-min(was, now); came != 0 {
		dead := uint64(float64(grew) * min(1, float64(died)/float64(came)))
		behind = max(behind, dead-min(dead, now/4))
	}
	return min(behind, now) // what came meanwhile and nothing reached, the sweep has freed
}

// stepOn makes a step and, once the list is empty, has the roots read again, and
// the goroutine's stack and the tables of weak keys with them, until such a round
// finds little, or not much less than the one before: what a stale word names, or
// a key, may lead to much. Then the records are looked at ahead of the sweep
// (lookAhead). It reports whether the last step is to come now.
func (h *Heap) stepOn(most time.Duration) bool {
	m, test, start := &h.steps, h.cfg.Steps.Every != 0, h.stepNow()
	if m.ready && m.marksLeft() {
		if h.step(most); m.marksLeft() {
			return false
		}
	}
	for !m.ready {
		h.step(most - (h.stepNow() - start))
		if m.marksLeft() {
			return false
		}
		h.youngDone(h.reached(nil))
		if m.looking {
			break
		}
		took := m.spent - m.before
		if m.rounds != 0 && (took <= stepShort || m.rounds > 1 && took > m.round*3/4 || m.rounds == stepRounds) {
			break
		}
		m.rounds++
		h.stepRoots()
		m.round, m.before = took, m.spent
		if test || h.stepNow()-start >= most {
			return false
		}
	}
	for m.youngDue && m.toldOf != h.hostRoots.known {
		// Go has told of more since the roots were read. Of those that were passed by
		// some are not of the youngest any more, and may lead to much.
		h.stepRoots()
		h.step(most - (h.stepNow() - start))
		if test || m.marksLeft() {
			return false
		}
	}
	if m.youngDue {
		// All that the script keeps is marked, but for what it makes meanwhile.
		if !h.stepYoung(most-(h.stepNow()-start)) || test {
			return false
		}
	}
	if !m.ahead {
		m.looking = true
		m.ahead = h.lookAhead(most - (h.stepNow() - start))
		if !m.ahead || test || m.marksLeft() {
			return false
		}
	}
	// What the program has made during the look, and keeps, is reached by the roots
	// alone, much of it by the goroutine's stack: a tree of 190,000 objects that a tool
	// was parsing had the last step take 8 ms to mark it.
	for !m.ready && m.kept >= stepFresh && m.anew < stepRounds {
		m.anew++
		h.stepRoots()
		m.youngDue = true // and more of them have come
		h.step(most - (h.stepNow() - start))
		if m.marksLeft() || h.stepNow()-start >= most {
			return false
		}
		if !h.stepYoung(most-(h.stepNow()-start)) || h.stepNow()-start >= most {
			return false
		}
	}
	// A few words of the stack may lead to much that nothing else has led to: 23
	// objects to 76,000. The last step reads it once more, whatever it finds, so that
	// it is read here just before, where the marking can be cut short. Each read is
	// followed by steps that have ever less to mark, and there are stepRounds of them
	// at the most: the mark ends.
	if m.late < stepRounds {
		m.late++
		h.stepStack()
		if m.marksLeft() {
			if h.step(most - (h.stepNow() - start)); m.marksLeft() {
				return false
			}
		}
		if m.ready && h.stepNow()-start >= stepShort {
			return false // the pause was the marking's
		}
	}
	if !m.ready && !test && h.stepNow()-m.began >= stepShort {
		// The last step has the next pause to itself, and that soon: what has been
		// allocated by then a minor collection is to look at first.
		m.ready = true
		h.minorTrigger = min(h.minorTrigger, h.cfg.MinorTrigger/16)
		h.reconcileLimit()
		return false
	}
	return true
}

// reach is how much a mark has come to: of the heap's own bytes, and of the payloads' on
// Go's heap.
type reach struct{ own, payloads uint64 }

func (r *reach) add(from, to reach) {
	r.own += to.own - min(to.own, from.own)
	r.payloads += to.payloads - min(to.payloads, from.payloads)
}

// reached is what the mark has come to by v, or the open one by its steps so far where v is
// nil, but for what was made since that was opened.
func (h *Heap) reached(v *Visitor) reach {
	m, grown := &h.steps, uint64(0)
	if m.on {
		grown = m.grown
	}
	if v == nil {
		return reach{m.liveBytes - min(m.liveBytes, grown), m.payloads}
	}
	return reach{v.liveBytes - min(v.liveBytes, grown), v.payloads}
}

// stepYoung marks what the host's youngest values lead to, for as long as it is given, and
// reports whether nothing is left of that.
func (h *Heap) stepYoung(most time.Duration) bool {
	start := h.stepNow()
	h.busy = true
	h.steps.beforeYoung, h.steps.youngDue, h.steps.onYoung = h.reached(nil), false, true
	h.beginStep()
	v := &Visitor{h: h, isMajor: true, stepping: true}
	h.markYoung(v)
	h.stepLoose(v)
	h.endStep(v)
	h.busy = false
	took := h.stepNow() - start
	h.steps.spent += took
	if h.step(most - took); h.steps.marksLeft() {
		return false
	}
	h.youngDone(h.reached(nil))
	return true
}

// youngDone is that nothing is left on the open mark's list, which has come to now: what is
// found from here on the script keeps, or its stack.
func (h *Heap) youngDone(now reach) {
	if m := &h.steps; m.onYoung {
		m.onYoung = false
		h.hostRoots.young.add(m.beforeYoung, now)
	}
}

// stepStack puts what the goroutine's stack refers to on the open mark's list.
func (h *Heap) stepStack() {
	start := h.stepNow()
	h.busy = true
	h.beginStep()
	v := &Visitor{h: h, isMajor: true, stepping: true}
	h.scanGoStack(v)
	h.stepLoose(v)
	h.endStep(v)
	h.busy = false
	took := h.stepNow() - start
	h.steps.spent, h.steps.again = h.steps.spent+took, h.steps.again+took
}

// goGrew reports whether the mark is waited for on Go's account and what is alive
// on Go's heap has grown by half since it was opened, or 32 MB if that is more.
//
// Only a cycle that has ended since can say so, and it finds what was made before the
// opening too: what the cycle before that one had found alive is no measure of what
// there was then. A cycle under way as the mark was opened ended right after with all
// that a script had queued by then, and had the mark done at once, 0.7 to 1.2 seconds
// of it, with nothing made since. So it is measured against all objects there were,
// dead ones among them, until a cycle has found fewer.
func (m *stepMark) goGrew() bool {
	if !m.forGo {
		return false
	}
	cycles, live, _ := gopace.Now()
	if cycles == m.goCycles {
		return false
	}
	if live >= m.goWas+max(m.goWas/2, 32<<20) {
		return true
	}
	m.goCycles, m.goWas = cycles, min(m.goWas, live)
	return false
}

// stepNow is the time the steps go by. It stands still while a heap that is
// checked looks at all it has, which would else have its steps be short, late and
// many, and its marks open for longer than a script's.
//
// Go's own clock would not do on Windows, where it may stand for 15 ms: a step
// would not know that its time is up, and what a collection takes, by which much
// goes, would be read as nothing.
func (h *Heap) stepNow() time.Duration { return h.spanNow() - h.steps.checking }

// spanNow is the clock of short spans.
func (h *Heap) spanNow() time.Duration {
	if hooks := h.cage.hooks; hooks != nil && hooks.Clock != nil {
		return hooks.Clock()
	}
	return spanclock.Now()
}

// notCounted ends a check that began at start, by spanNow.
func (h *Heap) notCounted(start time.Duration) { h.steps.checking += h.spanNow() - start }

// stepDue reports whether a step may be made between two turns of the host's,
// which need not allocate: once four times as long has passed as the last took,
// or a cycle of Go's has run that found much more alive (AfterGoCycle). A mark that
// CollectIdle opened goes on by that: a host that calls often and allocates little is
// not to make its steps, nor its end.
//
// It is asked several times a turn, some of which are hardly longer than a look at the
// clock: the first no holds for the turn, unless a step is made in it, or for quietTurns
// calls of the host's (DueAtEnd).
func (h *Heap) stepDue() bool {
	m := &h.steps
	if !m.on || m.byIdle || h.cfg.Steps.Every != 0 {
		return false
	}
	if m.cycled {
		return true
	}
	if m.noTurn == h.turns && m.noOf == m.ended {
		return false
	}
	if h.stepNow()-m.ended >= 4*m.took {
		return true
	}
	m.noTurn, m.noOf = h.turns, m.ended
	return false
}

// openedFor has a major collection that is due, but which nobody waits for, be
// made in steps if it is long enough to be worth it, and reports whether it is:
// also where one is open. quiet says that it is Polled's, at whose end the heap
// gives back what it can.
func (h *Heap) openedFor(quiet bool) bool {
	m := &h.steps
	if h.cfg.Steps.Every != 0 {
		return false // whose steps come with minor collections alone
	}
	if !m.on {
		h.lookAgain()
		if !h.inSteps() || h.inUse() < stepsLeast || h.cfg.Stress != 0 {
			return false
		}
		m.hold = true
		h.collectMinor()
		m.hold = false
		if !m.on {
			h.openMark()
		}
	}
	m.quiet, m.forGo = m.quiet || quiet, m.forGo || !quiet
	return true
}

// lastStep ends the open mark, right after a minor collection.
func (h *Heap) lastStep() {
	if h.cage.fences != nil {
		defer h.explainFaults()()
	}
	m := &h.steps
	quiet, onGo, inUse := m.quiet, m.onGo, m.from
	m.quiet, m.forGo = false, false
	if quiet {
		h.givingBack = true
	}
	h.minorTrigger = h.cfg.MinorTrigger
	h.collectMajor()
	h.givingBack = false
	if quiet {
		h.giveBack(onGo - min(onGo, h.onGo()))
		h.quietNext(inUse)
	}
}

// markRest is the last step's own part, right after a minor collection: all
// that is on the lists, and what a function's caches and its compiled code were
// given. What they name is weak, or as good as a root, and changes at every
// fill, of which the runtime has a list of its own (TraceFilled). v's visits are
// a major collection's from here on.
func (h *Heap) markRest(v *Visitor) {
	m := &h.steps
	m.stats.Finished++
	h.beginStep()
	for i := range m.large {
		h.worklist = append(h.worklist, m.large[i].ref)
	}
	m.large = m.large[:0]
	if h.TraceFilled != nil {
		h.TraceFilled(v)
	}
	h.beginWalks()
	for _, p := range m.walks {
		p.TracePayload(v)
	}
	clear(m.walks)
	m.walks = m.walks[:0]
	v.liveBytes, v.liveCount, v.payloads = v.liveBytes+m.liveBytes, v.liveCount+m.liveCount, v.payloads+m.payloads
}

// endMark closes a mark in steps: the lines it reached are the ones in use.
func (h *Heap) endMark() {
	m := &h.steps
	m.on, m.minors = false, 0
	m.starts = nil // goStack has them
	h.lineMark = 1
	m.ephemerons = m.ephemerons[:0]
	for _, ch := range h.cage.chunks {
		if !ch.committed {
			continue
		}
		for _, blk := range ch.blocks {
			if blk.fenced {
				continue
			}
			blk.reachedLines()
		}
	}
}

// reachedLines has the lines that a mark in steps reached be the marked ones.
func (b *blockMeta) reachedLines() {
	marks := &b.hdr().lineMarks
	for l := 0; l < LinesPerBlock; l += 8 {
		w := (*uint64)(unsafe.Pointer(&marks[l]))
		*w = *w >> 1 & 0x0101010101010101
	}
}

// stepLook is what checkStep and checkSteps note, kept from one to the next:
// a run that has nothing but such looks to do makes tens of thousands. The sets
// are empty and the lists false between them.
type stepLook struct {
	asks    *recordLook // Ask's
	refs    refSet
	records [][]bool // by table and number
	traced  []bool
	starts  []uint64
	// spare is what the next mark in steps may have for its starts: in a run
	// that opens one at every few collections nothing else was so much of what
	// the collector allocated.
	spare []uint64
}

// bytes is what l takes of Go's heap.
func (l *stepLook) bytes() uint64 {
	n := l.refs.bytes() + uint64(cap(l.traced)) + uint64(cap(l.starts)+cap(l.spare))*8
	for _, of := range l.records {
		n += uint64(cap(of))
	}
	return n
}

// recordsOf is the list of the records of a table, n of them.
func (l *stepLook) recordsOf(table, n int) []bool {
	for table >= len(l.records) {
		l.records = append(l.records, nil)
	}
	if of := l.records[table]; n > len(of) {
		l.records[table] = append(of, make([]bool, n-len(of))...)
	}
	return l.records[table]
}

// oldObjects gives f each object there is, in a heap that knows its objects one
// by one, right after a minor collection.
func (h *Heap) oldObjects(f func(Ref)) {
	h.settleSpans()
	for i := range h.spans.objs {
		f(h.spans.objs[i].ref)
	}
	for _, e := range h.oldLOS {
		f(e.ref)
	}
}

// What counts as reached refers only to what does. That holds between two steps, and
// at the end of the mark, of every object, table of properties and record that has
// the mark's color or number, alive or not, however it came by that: a step scanned it
// (visit, drainWorklistFast, drainAhead), or a minor collection kept it (drainPromoted).
// Only while a minor collection runs is there an exception, what it has noted and what
// it was told was written, until handOn gives it to the mark; and what is on the mark's
// lists has yet to be looked at. Weak edges are none: the keys of a weak table, and
// what caches took, which the last step asks for (TraceFilled).
//
// What is dead is held to it as well. It stays until the next major collection, and a
// stale word of the stack may have that one, or a minor collection, scan it: a
// reference of it to what this mark has the sweep free would then be followed.

// checkStep, in a heap that knows its objects one by one, looks after a step at
// every object and record that the open mark has been through, and fails where
// one refers to an object that is not reached: a store that no barrier told of.
func (h *Heap) checkStep() { h.checkReached(false) }

// checkReached is that, and with ends set the look before the sweep, when no list has
// anything. checkSteps has found by then what lives and was missed; what is left to
// find is what is dead, is kept, and refers to what is not.
func (h *Heap) checkReached(ends bool) {
	m := &h.steps
	reached := h.alsoLive
	look := &h.spans.look
	listed := &look.refs
	for _, ref := range m.work {
		listed.add(ref)
	}
	for _, a := range m.large {
		listed.add(a.ref)
	}
	for _, rr := range m.records {
		look.recordsOf(int(rr.table), len(h.records[rr.table].slots))[rr.id] = true
	}
	defer func() {
		for _, ref := range m.work {
			listed.remove(ref)
		}
		for _, a := range m.large {
			listed.remove(a.ref)
		}
		for _, rr := range m.records {
			look.records[rr.table][rr.id] = false
		}
	}()
	var by Ref
	var rec recordRef
	of := func() string {
		if by != RefNull {
			return h.nameObject(by)
		}
		return h.nameRecord(rec.table, rec.id)
	}
	v := &Visitor{h: h, isMajor: true, asMajor: true}
	v.onVisitRef = func(ref Ref) {
		if c := h.Header(ref).Color(); c != reached && c != ColorImmortal {
			panic("heap: a mark in steps has been through " + of() + ", which refers to " + h.nameObject(ref) + ", not reached")
		}
	}
	v.onRecord = func(table RecordTable, id uint32) {
		if s := h.records[table].slots; int(id) < len(s) && s[id].inUse && s[id].mark != h.recordMarkGen {
			panic("heap: a mark in steps has been through " + of() + ", which has " + h.nameRecord(table, id) + ", not reached")
		}
	}
	h.oldObjects(func(ref Ref) {
		hdr := h.Header(ref)
		if hdr.Kind == KindPropStore && !ends {
			// Looked at with its object, whose barrier tells of it. One that the
			// stack alone holds has an object the mark has not come to.
			return
		}
		if hdr.Color() == reached && hdr.Kind != KindEphemeronTable && !listed.has(ref) {
			by = ref
			h.scan(ref, v)
		}
	})
	by = RefNull
	// What the runtime lists elsewhere, a template's caches and its code, the
	// last step visits by that (TraceFilled).
	told := &Visitor{h: h, asMajor: true, told: true, onVisitRef: v.onVisitRef, onRecord: v.onRecord}
	for tbl := range h.records {
		v := v
		if RecordTable(tbl) == RecordTemplate {
			v = told
		}
		slots := h.records[tbl].slots
		listed := look.recordsOf(tbl, len(slots))
		for id := range slots {
			if s := &slots[id]; s.inUse && s.rec != nil && s.mark == h.recordMarkGen && !listed[id] {
				rec = recordRef{RecordTable(tbl), uint32(id)}
				s.rec.TraceRecord(v)
			}
		}
	}
	Ran.StepLooks.Add(1)
}

// checkSteps, in such a heap, marks once more, at a stroke, at the end of a mark
// in steps, and fails where that reaches an object or a record that the steps
// did not. It leaves the marks as they were.
func (h *Heap) checkSteps() {
	look := &h.spans.look
	kept, had := &look.refs, 0
	h.oldObjects(func(ref Ref) {
		hdr := h.Header(ref)
		if hdr.Color() == h.liveColor {
			kept.add(ref)
			had++
		}
		hdr.Flags &^= ColorMask
	})
	for tbl := range h.records {
		slots := h.records[tbl].slots
		keptRecord := look.recordsOf(tbl, len(slots))
		for id := range slots {
			s := &slots[id]
			keptRecord[id] = s.inUse && s.mark == h.recordMarkGen
		}
	}
	if n := len(h.tracedRefs.slots); n > len(look.traced) {
		look.traced = make([]bool, n+n/4)
	}
	traced := look.traced
	for i := range h.tracedRefs.slots {
		s := &h.tracedRefs.slots[i]
		traced[i] = s.inUse && s.mark == h.tracedRefs.markGen
	}
	s, ephemerons, loose := &h.goStack, append([]Ref(nil), h.ephemerons...), h.loose
	before, starts := s.before, s.starts
	if len(starts) > len(look.starts) {
		look.starts = make([]uint64, len(starts))
	}
	s.starts, s.ready = look.starts[:len(starts)], false
	clear(s.starts)
	h.ephemerons, h.loose = nil, nil
	settled := h.steps.settled
	h.steps.settled = nil
	h.nextRecordMark()
	h.beginTracedRefsMajor()
	if h.HoldAtoms != nil {
		h.HoldAtoms(false)
	}
	h.steps.known = kept
	if h.OnMajorStart != nil {
		h.OnMajorStart()
	}
	young := h.hostRoots.young
	h.markAll(&Visitor{h: h, isMajor: true})
	h.steps.known, h.hostRoots.young = nil, young
	if h.HoldAtoms != nil {
		h.HoldAtoms(true)
	}

	found := 0
	h.oldObjects(func(ref Ref) {
		if h.Header(ref).Color() != h.liveColor {
			return
		}
		if found++; !kept.has(ref) {
			panic("heap: a mark in steps has not reached " + h.nameObject(ref) + ", of " + h.holderOf(ref))
		}
	})
	for tbl := range h.records {
		slots := h.records[tbl].slots
		for id := range slots {
			if sl := &slots[id]; sl.inUse && sl.mark == h.recordMarkGen && !look.records[tbl][id] {
				panic("heap: a mark in steps has not reached " + h.nameRecord(RecordTable(tbl), uint32(id)))
			}
		}
	}
	Ran.Steps.Add(1)
	Ran.StepsKept.Add(uint64(had))
	Ran.StepsMore.Add(uint64(had - found))

	s.before, s.starts, s.ready = before, starts, false
	h.ephemerons, h.loose = ephemerons, loose
	h.steps.settled = settled
	h.oldObjects(func(ref Ref) {
		if kept.has(ref) {
			kept.remove(ref)
			hdr := h.Header(ref)
			hdr.Flags = hdr.Flags&^ColorMask | h.liveColor
		}
	})
	for tbl := range h.records {
		slots := h.records[tbl].slots
		for id := range slots {
			if look.records[tbl][id] {
				look.records[tbl][id], slots[id].mark = false, h.recordMarkGen
			}
		}
	}
	for i := range h.tracedRefs.slots {
		s := &h.tracedRefs.slots[i]
		if s.inUse && s.mark == h.tracedRefs.markGen && !traced[i] {
			panic(fmt.Sprintf("heap: a mark in steps has not reached the traced reference %d, of %#x", i, uint64(s.val)))
		}
		if s.mark = 0; traced[i] {
			s.mark = h.tracedRefs.markGen
		}
	}
}

// unknown fails for ref, which the second mark comes to and the steps did not:
// here, where the calls say by what.
func (m *stepMark) unknown(h *Heap, ref Ref) {
	if c := h.Header(ref).Color(); c == ColorImmortal || c == h.liveColor {
		return
	}
	m.known = nil
	panic("heap: a mark in steps has not reached " + h.nameObject(ref) + ", of " + h.holderOf(ref))
}

// nameRecord names a record, with what it says of itself, if it does.
func (h *Heap) nameRecord(table RecordTable, id uint32) string {
	rec := h.records[table].slots[id].rec
	of := ""
	if s, ok := rec.(fmt.Stringer); ok {
		of = ", " + s.String()
	}
	return fmt.Sprintf("the record %d of table %d (%T%s)", id, table, rec, of)
}

func (h *Heap) nameObject(ref Ref) string {
	hdr := h.Header(ref)
	return fmt.Sprintf("%#x (kind %d, flags %#x, %d bytes)", ref, hdr.Kind, hdr.Flags, h.AllocSize(ref))
}

// holderOf is one of all that is marked and refers to ref, a record that does,
// or the roots that do.
func (h *Heap) holderOf(ref Ref) string {
	found := false
	v := &Visitor{h: h, isMajor: true, asMajor: true}
	v.onVisitRef = func(r Ref) { found = found || r == ref }
	v.onRecord = func(RecordTable, uint32) {}
	by := RefNull
	h.oldObjects(func(o Ref) {
		if !found && h.Header(o).Color() == h.liveColor {
			if h.scan(o, v); found {
				by = o
			}
		}
	})
	if by != RefNull {
		return h.nameObject(by)
	}
	for tbl := range h.records {
		for id, sl := range h.records[tbl].slots {
			if sl.inUse && sl.rec != nil && sl.mark == h.recordMarkGen {
				if sl.rec.TraceRecord(v); found {
					return fmt.Sprintf("the record %d of table %d (%T)", id, tbl, sl.rec)
				}
			}
		}
	}
	for _, r := range []struct {
		name  string
		trace func()
	}{
		{"a stack of values", func() {
			for _, st := range h.stacks {
				st.prepareAndTrace(v, false)
			}
		}},
		{"a handle", func() { h.prepareAndTraceHandles(v, false) }},
		{"a root of the host", func() { h.traceHostRoots(v) }},
		{"the runtime's roots", func() { h.TraceRoots(v) }},
	} {
		if r.trace(); found {
			return r.name
		}
	}
	return "the goroutine's stack, a slot that may hold a number, or what a major collection keeps last"
}
