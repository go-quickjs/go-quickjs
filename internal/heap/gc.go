package heap

import (
	"math"
	"slices"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// Visitor visits strong GC roots and object edges during tracing.
type Visitor struct {
	h          *Heap
	isMajor    bool
	liveBytes  uint64
	liveCount  uint64
	payloads   uint64      // the bytes on Go's heap of the objects gone through
	promoted   uint64      // of liveBytes, what counts as reached by an open mark (drainPromoted)
	onVisitRef func(Ref)   // optional override used by VerifyMinor
	probe      bool        // Probe's
	skipsOld   bool        // a minor collection's, which passes over what inOldBlock says is old
	remembered *remembered // the check's of that name
	stepping   bool        // of a mark in steps, but for its last step
	notes      bool        // a minor collection's, whose references, records and atoms an open mark is given too (noteRoot)
	handing    bool        // PassesAll
	asMajor    bool        // onVisitRef is given what a major collection would visit
	told       bool        // PassesCaches
	counts     bool        // MinorVisits' and MajorVisits', which is given what a collection would be
	passes     bool        // of a look that does not mark, which PassesSeen is to say true of
	onRecord   func(table RecordTable, id uint32)
	budget     int // one more than the objects drainWorklistFast may still scan, 0 for all
}

// VisitRef marks ref if not yet live under the current collection.
func (v *Visitor) VisitRef(ref Ref) {
	if ref == RefNull {
		return
	}
	if v.onVisitRef != nil {
		v.onVisitRef(ref)
		return
	}
	if v.notes {
		v.h.noteRoot(ref)
	}
	if v.skipsOld && v.h.inOldBlock(ref) {
		return
	}
	v.h.visit(ref, v)
}

// Notes reports whether v is a minor collection's that gives an open mark what
// the runtime's own lists have it visit: then also what only a major collection
// needs of them, a layout or an atom.
func (v *Visitor) Notes() bool { return v.notes }

// VisitPassing is VisitRef for what a minor collection alone holds, as it has no
// other to ask, and a major one lets go of: an open mark is not given it.
func (v *Visitor) VisitPassing(ref Ref) {
	notes := v.notes
	v.notes = false
	v.VisitRef(ref)
	v.notes = notes
}

// VisitValue marks val if it holds a HeapRef or RecordNumber.
func (v *Visitor) VisitValue(val Value) {
	if val.IsHeapRef() {
		v.VisitRef(val.Ref())
	} else if val.IsRecordNumber() {
		table, id := val.Record()
		v.VisitRecord(table, id)
	}
}

// IsMajor reports whether this visitor belongs to an active Major GC mark
// phase (not minor GC or a verifier walk).
func (v *Visitor) IsMajor() bool { return v.isMajor && (v.onVisitRef == nil || v.asMajor) }

// IsVerifying reports whether this visitor is a read-only verifier walk that
// must not mutate stack slots. Remembering's is none: it is to be given what a
// minor collection would visit, and meets no stack.
func (v *Visitor) IsVerifying() bool {
	return v.onVisitRef != nil && v.remembered == nil && !v.asMajor && !v.counts
}

// PassesAll reports whether v is an open mark's that is handed on an owner it has
// reached (handOn). Of a list that notes what it was given since the last collection
// it needs nothing: each of the entries was there as it came to the owner, or is new
// to the first minor collection after it was written, which told the mark of it in
// the same pause (collectMinor). Such a list has no VisitLoose, of which none tells.
func (v *Visitor) PassesAll() bool { return v.handing }

// PassesSeen reports whether v is a minor collection's, which has no need of what
// the last collection visited, unless something was written there since: a list, of
// roots or of an owner that was written, that notes what it was given since gives v
// that alone.
func (v *Visitor) PassesSeen() bool {
	return !v.isMajor && (v.onVisitRef == nil || v.counts || v.passes)
}

// Sweeps reports whether v's is the marking of a collection that goes on to free what
// it did not reach, with no script between: not a step of a mark, nor a look that a
// check makes.
func (v *Visitor) Sweeps() bool { return v.onVisitRef == nil && !v.stepping }

// IsChecking reports whether this visitor marks once more what a mark in steps has
// marked (checkSteps): it is to be given what is there, and nothing is to be let go
// of for it, which would hide what the steps did not reach.
func (v *Visitor) IsChecking() bool { return v.h.steps.known != nil }

// Probe is a visitor that marks nothing: it calls f with each reference it is
// given, and passes over records.
func (h *Heap) Probe(f func(Ref)) *Visitor { return &Visitor{h: h, onVisitRef: f, probe: true} }

// Skips reports, to a visitor of Probe's, whether the next minor collection
// looks at the record (table, id) itself, as it has been touched since the
// last: what it names is then no other's to list. Remembering's skips every
// record, each of which it is given for itself.
func (v *Visitor) Skips(table RecordTable, id uint32) bool {
	if v.remembered != nil {
		return id != 0
	}
	return v.probe && id != 0 && int(id) < len(v.h.records[table].slots) && v.h.records[table].slots[id].touched
}

// SkipsAtoms reports whether v is a minor collection's, which frees no atom and
// is given every atom's symbol as a root (TraceRoots): it need be told of none.
// A heap that is checked is told of them all the same, and finds a dead one.
func (v *Visitor) SkipsAtoms() bool { return v.skipsOld }

// Mark tells the major collections' marks apart, so that what several records
// share need be visited once a mark. It is 0 for a visitor that marks nothing, or
// for a minor collection alone, which is to be given everything.
func (v *Visitor) Mark() uint32 {
	if !v.isMajor || v.onVisitRef != nil || v.onRecord != nil {
		return 0
	}
	return v.h.recordMarkGen
}

// VisitAtom marks a dynamic atom ID during collections.
func (v *Visitor) VisitAtom(id uint32) {
	if v.h.OnVisitAtom != nil && (!v.skipsOld || v.notes) {
		v.h.OnVisitAtom(v, id)
	}
}

// VisitRecord marks a record number (table, id) during collections.
func (v *Visitor) VisitRecord(table RecordTable, id uint32) {
	v.h.visitRecord(table, id, v)
}

// RequestMajorGC schedules a major collection at the next safepoint.
func (h *Heap) RequestMajorGC() {
	if h != nil && !h.closed {
		h.majorDue = true
		h.setDue()
	}
}

// RequestMark is RequestMajorGC for who does without what has died since a mark
// in steps was opened: one that is open is ended at the next safepoint, and else
// one opened there, if the heap marks in steps and is large enough. Who finds
// that too little was freed asks again.
func (h *Heap) RequestMark() {
	if h != nil && !h.closed {
		h.markDue, h.gcDue = true, true
		h.setDue()
	}
}

// collectMark is what RequestMark asked for.
func (h *Heap) collectMark() {
	h.markDue = false
	m := &h.steps
	open := h.inSteps() && h.cfg.Steps.Every == 0 && h.inUse() >= stepsLeast
	if !m.on && !open {
		h.CollectMajor()
		return
	}
	h.goStack.enter()
	ending := m.on
	m.hold = true
	h.collectMinor()
	m.hold = false
	if !ending {
		if !m.on {
			h.openMark()
		}
		return
	}
	if m.on {
		h.lastStep()
	}
}

// inUse is what the heap has in use as its last collection left it, with
// what has been allocated outside the blocks since: what the trigger of a
// major collection goes by.
func (h *Heap) inUse() uint64 {
	return h.occupiedLineBytes + h.largeObjectBytes + h.externs.goBytes + h.recordBytes
}

// lastInUse is what the heap had in use at its last major collection, and the
// realms the host has had made since and still holds (EndBuilt): what growth
// is measured against.
func (h *Heap) lastInUse() uint64 { return h.lastMajorInUse + h.hostRoots.held.bytes }

// AfterGoCycle is called between turns once Go's collector has run since the
// last call. It frees the slots of what the host has dropped, and makes a major
// collection of a heap that is small, or where Go's heap and this one have
// grown; it reports whether it did.
//
// Small is MajorMinBytes, the least Go's heap grows by between its cycles, so
// that the collection costs about what the cycle has: a host that has Go
// collect, and then calls in, finds what it and the script have dropped gone --
// a realm, a WeakRef's target, an iterator to be stopped -- as where Go's
// collector had the script's objects too. The realms the host has dropped do
// not count, at what each was made of (EndBuilt): what a collection costs is by
// what lives, and a realm of its own for each request is what a host counts on
// having back.
//
// That is for a cycle the host has Go run (gopace.HostCycles). After another, Go's own
// or one that was asked for here, a small heap is collected once it has made as much as
// it had in use, which pays for the mark: a process of many runtimes has cycles all the
// time, for what each of them does, and each cycle would have all of them mark what has
// not changed. One that has made less is passed by, and collected once the runtime is
// left alone (IdleWorth). A cycle that this heap asked for counts as the host's, who may
// have had Go run one as the call returned and so got this one (gopace.Heap.Asked). Where
// that was another runtime's call, what the host dropped here goes after the next cycle, or
// once the runtime is left alone.
//
// A larger heap is collected where the realms dropped are half of it or more,
// and where what is alive on Go's heap beyond what the heap counts there has grown
// by as much as that and the heap itself were at its last major collection, and the
// two come to four times MajorMinBytes at least. What a dead object or record here
// keeps on Go's heap -- a program's code and syntax tree, by its template's record, or
// what a host's object holds -- is not counted here, or only in part, and shows in what
// Go's cycles find live alone. What is counted is no news: its own rule goes by it
// (dueAt), and both together had marked a program that only grows, whose promises have
// their payloads there, at each doubling.
// A cycle that finds Go's heap about as it was collects nothing,
// however many come: how often they do is by what a host allocates, and says
// nothing of what is dead here, while marking all of a large heap for each,
// on the script's thread, took up to 9% of a long run.
//
// What it frees kept memory on Go's heap that the cycle just over found live,
// and only the next one frees. That one is due at a goal set by what this one
// found, dead realms and all: Go's collector is told what of it has died.
func (h *Heap) AfterGoCycle() bool { return !h.closed && h.cycleTells() && h.collectDropped() }

// cycleTells lets go of what Go's cycle found dropped, and reports whether the
// collection AfterGoCycle speaks of is due.
func (h *Heap) cycleTells() bool {
	h.hostRoots.unheard = false
	h.SweepDroppedHostRoots()
	freed := h.droppedFreed()
	grown := h.goGrown(gopace.Live())
	inUse, dropped := h.inUse(), h.hostRoots.dropped
	made, hosts, asked := h.madeAll()-h.hostRoots.madeThen, gopace.HostCycles(), h.goPace.Asked()
	small := inUse <= h.cfg.MajorMinBytes+dropped
	paid := made >= h.lastInUse() || hosts > h.hostCycles || asked
	h.hostCycles = max(h.hostCycles, hosts)
	if !(small && paid) && (dropped == 0 || inUse > 2*dropped) && !grown && !freed {
		if small && !h.passedBy && (made != 0 || h.DroppedWaits()) {
			h.passedBy, h.idleWanted = true, true
		}
		h.noteGoal()
		return false
	}
	return true
}

// goGrown is told what the last of Go's cycles found live, and reports whether that has
// grown, beyond what the heap has counted on Go's, by as much as it and the heap were at
// the heap's last major collection. What is counted the heap's own rule goes by (dueAt).
//
// Where a major collection has run since the last call, the cycle may have come before
// it or after. What is new is then reckoned with the most that was counted, and what
// there was with the least: none is taken for new that the heap has let go of.
func (h *Heap) goGrown(live uint64) bool {
	least, most := h.onGo(), h.onGo()
	if h.countedBefore != 0 {
		least, most = min(least, h.lastMajorOnGo), max(most, h.countedBefore)
		h.countedBefore = 0
	}
	rest, had := live-min(live, most), live-min(live, least)
	low := h.goRestLow
	if low == 0 {
		// The first since the last major collection: what the cycle before
		// that one found was more, if it freed much.
		low = h.goRest
	}
	if low == 0 || had < low {
		low = had
	}
	h.goRest, h.goRestLow = had, low
	last := h.lastInUse()
	return rest+last >= max(2*(low+last), 4*h.cfg.MajorMinBytes)
}

const (
	// quietFirst is how long after its last major collection a heap is collected
	// whatever it has allocated: as Go's own collector does.
	quietFirst = 2 * time.Minute
	// quietMost is the longest it comes to where that finds nothing.
	quietMost = 32 * time.Minute
	// quietTurns is how many turns, or polls of a script that runs on, lie
	// between two looks at the clock.
	quietTurns = 16
)

// Polled is called as a turn ends, and at each poll of a script that runs on.
// A heap that has allocated too little for a major collection for a while
// (quiet), as one does that is called now and then, or whose script is one loop
// that never ends, is due one all the same (collectQuiet): what its script let
// go of had stayed for good.
func (h *Heap) Polled() {
	if h.turns++; h.turns%quietTurns != 0 || h.closed || h.steps.on && h.steps.byIdle || time.Since(h.majorEnd) < h.quiet {
		return
	}
	h.quietDue, h.majorDue = true, true
	h.setDue()
}

const (
	// turnLarge is how much a heap has in use of large objects, and has allocated
	// of them since its last major collection, where the end of a turn may make
	// one.
	turnLarge = 8 << 20
	// turnMost is the longest a collection made there may be thought to take.
	turnMost = 10 * time.Millisecond
	// turnFirst is what a new heap has to spend on them.
	turnFirst = 4 * time.Millisecond
	// turnShare is the part of the time that goes by which it has besides.
	turnShare = 256
)

// TurnEnded is called as a turn ends, and nothing of the runtime's runs until
// the host calls again, which it may never do: a large object that the turn has
// let go of, and the steps in which its arrays grew, would stay until then. A
// heap with much of them is due a major collection here where they are others
// than its last one found, or where that one was made while a script ran, and
// found alive what the script held. But those made for this are to take no more
// than turnShare of the time in the long run: a host that calls often is not to
// pay for one that does not call again.
//
// Small objects do not count. What is left of them has come through minor
// collections, and is as likely to be what the host has loaded as what the
// turn has let go of.
func (h *Heap) TurnEnded() {
	h.Polled()
	if h.largeObjectBytes >= turnLarge && (h.majorInTurn || h.losTaken >= turnLarge) && int32(h.turns-h.turnNext) >= 0 {
		h.turnLarge()
	}
}

// turnLarge is TurnEnded where a collection may be due.
func (h *Heap) turnLarge() {
	if h.closed || h.steps.on || h.cfg.Stress != 0 {
		return
	}
	now := time.Now()
	h.turnTime = min(h.turnTime+now.Sub(h.turnLook)/turnShare, turnMost)
	h.turnLook = now
	// It marks what the last one left, and what small objects have come through
	// minor ones since.
	takes := h.turnCost * float64(max(h.lastInUse(), h.occupiedLineBytes))
	if time.Duration(takes) > h.turnTime {
		h.turnNext = h.turns + quietTurns
		return
	}
	h.turnMajor = true
	h.RequestMajorGC()
}

// AgeForTest has the last major collection, and the last look for one as a turn
// ended, be d longer ago.
func (h *Heap) AgeForTest(d time.Duration) {
	h.majorEnd, h.turnLook = h.majorEnd.Add(-d), h.turnLook.Add(-d)
}

// collectQuiet collects all for Polled. Marking a large heap that nothing has
// let go of is the script's time lost, so that each collection that gives back
// less than a sixteenth has the next wait twice as long, up to quietMost.
func (h *Heap) collectQuiet() {
	h.goStack.enter()
	if h.openedFor(true) {
		h.majorDue, h.quietDue = false, false
		return
	}
	inUse := h.inUse()
	h.CollectAll()
	h.quietNext(inUse)
}

// quietNext says when Polled has the heap collected next, which has been for it
// and had inUse in use before.
func (h *Heap) quietNext(inUse uint64) {
	if h.inUse() > inUse-inUse/16 {
		h.quiet = min(2*h.quiet, quietMost)
	} else {
		h.quiet = quietFirst
	}
}

// Safepoint checks for deferred GC work, background Go GC completions, or
// Checks.Stress. Calling Safepoint inside a noGC critical section panics.
// Returns immediately if the heap is closed.
func (h *Heap) Safepoint() { h.safepoint(0, true) }

// SafepointAfter is Safepoint for a runtime poll that may fire sooner than
// OnDue asked; under Checks.Stress it accumulates steps until dueIn elapses
// while always running real collection triggers immediately.
func (h *Heap) SafepointAfter(steps int) { h.safepoint(steps, false) }

func (h *Heap) safepoint(steps int, force bool) {
	if h.closed {
		return
	}
	if h.noGC > 0 {
		panic("heap: Safepoint called inside noGC critical section")
	}
	// Read before it is written: each job of a promise ends at a safepoint.
	if h.bgGoGCDone.Load() && h.bgGoGCDone.Swap(false) {
		h.SweepDroppedHostRoots()
	} else {
		h.LookDropped()
	}
	if h.cfg.Stress != 0 {
		if !force && !h.gcDue && !h.majorDue && !h.markDue && !h.quietDue && !h.stepDue() {
			if steps < 1 {
				steps = 1
			}
			h.stressSteps += steps
			if need := h.dueIn(); h.stressSteps < need {
				h.askStressIn(need - h.stressSteps)
				return
			}
		}
		h.stressSteps = 0
		h.stressed++
		if h.hostRoots.told {
			h.collectDropped()
		} else if h.majorDue || h.markDue || h.cfg.Stress == StressMajor {
			if !h.majorDue && !h.markDue {
				Ran.StressMajor.Add(1)
			}
			h.CollectMajor()
		} else {
			Ran.StressMinor.Add(1)
			h.CollectMinor()
		}
		// The next safepoint is wanted too.
		h.askStress()
		return
	}
	if h.hostRoots.told && h.collectDropped() {
		return
	}
	if h.quietDue {
		h.collectQuiet()
		return
	}
	if h.majorDue {
		h.CollectMajor()
		return
	}
	if h.markDue {
		h.collectMark()
		return
	}
	if h.gcDue || h.stepDue() {
		h.CollectMinor()
	}
}

// AllocSize returns the exact 8-byte aligned allocation extent of object ref.
func (h *Heap) AllocSize(ref Ref) uint64 {
	hdr := h.Header(ref)
	switch hdr.Kind {
	case KindObject:
		oh := h.ObjectHeader(ref)
		if oh.Aux16&ObjFlagHasExt != 0 {
			return ExoticAllocSize(oh.InlineCap)
		}
		return ObjectAllocSize(oh.InlineCap)
	case KindArray:
		return ArrayAllocSize(h.ArrayHeader(ref).InlineCap)
	case KindExotic:
		return ExoticAllocSize(h.ExoticHeader(ref).InlineCap)
	case KindFunction:
		fn := h.FunctionHeader(ref)
		capBytes := FunctionCaptureBytes(fn.FuncFlags, fn.Extra16)
		return alignUp64(uint64(FunctionHdrSize)+capBytes+uint64(fn.InlineCap)*ValueSize, 8)
	case KindValueArray, KindPropStore, KindEphemeronTable:
		sz, _, _ := ValueArraySize(h.ValueArrayHeader(ref).AllocCap)
		return sz
	case KindRawArray:
		sz, _ := RawArraySize(h.RawArrayHeader(ref).ByteCap)
		return sz
	case KindCell:
		return CellSize
	case KindAccessor:
		return AccessorSize
	case KindSymbol:
		return SymbolSize
	case KindFlatASCIIString:
		sh := (*StringHeader)(h.cage.ptrAt(ref))
		return alignUp64(uint64(StringHdrSize)+uint64(sh.ByteLen), 8)
	case KindFlatUTF8String:
		sh := (*StringHeader)(h.cage.ptrAt(ref))
		return alignUp64(uint64(FlatUTF8DataOffset)+uint64(sh.ByteLen), 8)
	case KindConsString, KindThinString:
		return ConsStringSize
	case KindExternString:
		return ExternStringSize
	case KindSliceString:
		return SliceStringSize
	case KindHeapBigInt:
		bi := (*HeapBigIntObj)(h.cage.ptrAt(ref))
		limbs := uint64(bi.Aux32)
		if bi.Pad > limbs {
			limbs = bi.Pad
		}
		return alignUp64(uint64(HeapBigIntHdrSize)+limbs*8, 8)
	case KindRecordWord:
		return alignUp64(uint64(RecordWordHdrSize)+uint64(hdr.Aux16)*8, 8)
	default:
		if hdr.Kind.IsExoticKind() {
			return ExoticAllocSize(h.ExoticHeader(ref).InlineCap) + uint64(exoticTail(hdr.Kind))
		}
		if h.CustomSize != nil {
			sz := h.CustomSize(ref, hdr.Kind)
			if sz >= HeaderSize {
				return alignUp64(sz, 8)
			}
		}
		return HeaderSize
	}
}

// markLines marks the Immix block lines covered by a non-LOS object.
// LOS objects (FlagLargeObj) have no block header and never touch line maps.
func (h *Heap) markLines(ref Ref, hdr *Header, size uint64) {
	if hdr.IsLarge() {
		return
	}
	addr := h.cage.addrOf(ref)
	off := addr & BlockMask
	blkPtr := unsafe.Add(h.cage.ptrAt(ref), -int(off))
	blkHdr := (*blockHeader)(blkPtr)

	first := int(off >> LineShift)
	last := int((off + uintptr(size) - 1) >> LineShift)
	for l := first; l <= last; l++ {
		blkHdr.lineMarks[l] |= h.lineMark
	}
}

func (h *Heap) visit(ref Ref, v *Visitor) {
	var ptr unsafe.Pointer
	if is64Bit == 1 {
		ptr = unsafe.Add(h.cage.basePtr, uintptr(ref)<<refShift)
	} else {
		ptr = h.cage.ptrAt(ref)
	}
	if h.lists() {
		if err := h.CheckRef(ref); err != nil {
			panic(err)
		}
		if h.steps.known != nil && !h.steps.known.has(ref) {
			h.steps.unknown(h, ref)
		}
	}
	hdr := (*Header)(ptr)
	c := hdr.Flags & ColorMask
	if c == h.liveColor || c == ColorImmortal || c == h.alsoLive {
		return
	}
	if !v.isMajor && h.inOldBlock(ref) {
		h.checkOld(ref)
	}
	// Mark with current liveColor and clear FlagLogged so future old->young writes
	// fire the barrier cleanly.
	hdr.Flags = (hdr.Flags &^ (ColorMask | FlagLogged)) | h.liveColor
	if h.goStack.on {
		h.noteStart(ref)
	}

	// Inline size calculation for the hottest kinds to avoid extra ptrAt calls.
	var sz uint64
	switch hdr.Kind {
	case KindObject:
		oh := (*ObjectHeader)(ptr)
		if oh.Aux16&ObjFlagHasExt != 0 {
			sz = uint64(ExoticHdrSize) + uint64(oh.InlineCap)*ValueSize
		} else {
			sz = uint64(ObjectHdrSize) + uint64(oh.InlineCap)*ValueSize
		}
	case KindArray:
		sz = uint64(ArrayHdrSize) + uint64((*ArrayHeader)(ptr).InlineCap)*ValueSize
	case KindValueArray, KindPropStore:
		if !hdr.IsCarded() {
			sz = uint64(ValueArrayHdrSize) + uint64((*ValueArrayHeader)(ptr).AllocCap)*ValueSize
		} else {
			sz = h.AllocSize(ref)
		}
	case KindFlatASCIIString:
		sz = alignUp64(uint64(StringHdrSize)+uint64((*StringHeader)(ptr).ByteLen), 8)
	case KindConsString, KindThinString:
		sz = ConsStringSize
	case KindCell:
		sz = CellSize
	default:
		sz = h.AllocSize(ref)
	}

	if !hdr.IsLarge() {
		var off uintptr
		if is64Bit == 1 {
			off = (uintptr(ref) << refShift) & BlockMask
		} else {
			off = h.cage.addrOf(ref) & BlockMask
		}
		blkHdr := (*blockHeader)(unsafe.Add(ptr, -int(off)))
		first, last := off>>LineShift, (off+uintptr(sz)-1)>>LineShift
		blkHdr.lineMarks[first] |= h.lineMark
		for l := first + 1; l <= last; l++ {
			blkHdr.lineMarks[l] |= h.lineMark
		}
	}

	v.liveBytes += sz
	v.liveCount++

	switch hdr.Kind {
	case KindFlatASCIIString, KindRawArray, KindHeapBigInt:
		// Pure leaves: no outgoing JS references, never pushed to worklist.
		return
	case KindEphemeronTable:
		if v.isMajor && hdr.IsCarded() {
			h.clearCards(ref, (*ValueArrayHeader)(ptr).AllocCap)
		}
		h.ephemerons = append(h.ephemerons, ref)
		return
	default:
		h.worklist = append(h.worklist, ref)
	}
}

func (h *Heap) drainWorklist(v *Visitor) {
	// Fast path for ordinary Minor/Major GC (v.onVisitRef == nil):
	// avoids Visitor.VisitRef indirection and repeated ptrAt/AllocSize calls.
	if v.onVisitRef == nil {
		h.drainMarks(v)
		if len(h.loose) != 0 {
			h.visitLoose(v)
		}
		return
	}
	for len(h.worklist) > 0 {
		n := len(h.worklist) - 1
		ref := h.worklist[n]
		h.worklist = h.worklist[:n]
		h.scan(ref, v)
	}
}

func (h *Heap) drainMarks(v *Visitor) {
	if h.steps.on && !v.isMajor {
		h.drainPromoted(v)
		return
	}
	for len(h.worklist) > 0 || len(h.recordWorklist) > 0 {
		h.drainSome(v)
		if len(h.recordWorklist) > 0 {
			h.drainRecordWorklist(v)
		}
	}
}

func (h *Heap) drainWorklistFast(v *Visitor) {
	isMajor := v.isMajor
	liveColor := h.liveColor
	// The colors of what is not marked again: of a minor collection while a mark
	// in steps is open, both that the old have.
	marked := uint32(1)<<liveColor | uint32(1)<<(h.alsoLive&ColorMask) | 1<<ColorImmortal
	scanning := h.goStack.on
	basePtr := h.cage.basePtr
	shapeSlots := h.records[RecordShape].slots
	markGen := h.recordMarkGen
	fastMark := is64Bit == 1 && !h.lists() // visit checks each
	lineMark := h.lineMark
	var addLiveBytes, addLiveCount uint64

	// markSlow handles unmarked refs for less common kinds or non-fastMark modes.
	markSlow := func(r Ref) {
		ptr := unsafe.Add(basePtr, uintptr(r)<<refShift)
		hdr := (*Header)(ptr)
		if !fastMark || hdr.Flags&FlagLargeObj != 0 {
			h.visit(r, v)
			return
		}
		switch hdr.Kind {
		case KindObject:
			oh := (*ObjectHeader)(ptr)
			if oh.Aux16&ObjFlagHasExt != 0 {
				h.visit(r, v)
				return
			}
			sz := uint64(ObjectHdrSize) + uint64(oh.InlineCap)*ValueSize
			hdr.Flags = (hdr.Flags &^ (ColorMask | FlagLogged)) | liveColor
			if scanning {
				h.noteStart(r)
			}
			off := (uintptr(r) << refShift) & BlockMask
			blkHdr := (*blockHeader)(unsafe.Add(ptr, -int(off)))
			if (off&127)+uintptr(sz) <= 128 {
				blkHdr.lineMarks[off>>7] |= lineMark
			} else {
				first := int(off >> 7)
				last := int((off + uintptr(sz) - 1) >> 7)
				for l := first; l <= last; l++ {
					blkHdr.lineMarks[l] |= lineMark
				}
			}
			addLiveBytes += sz
			addLiveCount++
			h.worklist = append(h.worklist, r)
		case KindArray:
			ah := (*ArrayHeader)(ptr)
			sz := uint64(ArrayHdrSize) + uint64(ah.InlineCap)*ValueSize
			hdr.Flags = (hdr.Flags &^ (ColorMask | FlagLogged)) | liveColor
			if scanning {
				h.noteStart(r)
			}
			off := (uintptr(r) << refShift) & BlockMask
			blkHdr := (*blockHeader)(unsafe.Add(ptr, -int(off)))
			if (off&127)+uintptr(sz) <= 128 {
				blkHdr.lineMarks[off>>7] |= lineMark
			} else {
				first := int(off >> 7)
				last := int((off + uintptr(sz) - 1) >> 7)
				for l := first; l <= last; l++ {
					blkHdr.lineMarks[l] |= lineMark
				}
			}
			addLiveBytes += sz
			addLiveCount++
			if ah.Flags&FlagHasExtern == 0 && ah.Vals == RefNull &&
				(!isMajor || ah.Aux32 == 0 || (ah.Aux32 < uint32(len(shapeSlots)) && shapeSlots[ah.Aux32].mark == markGen)) {
				if ah.Elems == RefNull {
					return
				}
				storeRef := ah.Elems - (ValueArrayHdrSize >> refShift)
				sc := (*Header)(unsafe.Add(basePtr, uintptr(storeRef)<<refShift)).Flags & ColorMask
				if marked&(1<<sc) != 0 {
					return
				}
			}
			h.worklist = append(h.worklist, r)
		case KindFlatASCIIString:
			sz := alignUp64(uint64(StringHdrSize)+uint64((*StringHeader)(ptr).ByteLen), 8)
			hdr.Flags = (hdr.Flags &^ (ColorMask | FlagLogged)) | liveColor
			if scanning {
				h.noteStart(r)
			}
			off := (uintptr(r) << refShift) & BlockMask
			blkHdr := (*blockHeader)(unsafe.Add(ptr, -int(off)))
			if (off&127)+uintptr(sz) <= 128 {
				blkHdr.lineMarks[off>>7] |= lineMark
			} else {
				first := int(off >> 7)
				last := int((off + uintptr(sz) - 1) >> 7)
				for l := first; l <= last; l++ {
					blkHdr.lineMarks[l] |= lineMark
				}
			}
			addLiveBytes += sz
			addLiveCount++
		default:
			h.visit(r, v)
		}
	}

	left := v.budget - 1
	for len(h.worklist) > 0 && left != 0 {
		left--
		n := len(h.worklist) - 1
		ref := h.worklist[n]
		h.worklist = h.worklist[:n]

		var ptr unsafe.Pointer
		if is64Bit == 1 {
			ptr = unsafe.Add(basePtr, uintptr(ref)<<refShift)
		} else {
			ptr = h.cage.ptrAt(ref)
		}
		hdr := (*Header)(ptr)
		if hdr.Flags&FlagHasExtern != 0 {
			if s := h.externAt(ptr, hdr); s != nil {
				v.payloads += s.bytes
				if p, ok := s.Data.(Payload); ok {
					p.TracePayload(v)
				}
			}
		}

		switch hdr.Kind {
		case KindObject:
			oh := (*ObjectHeader)(ptr)
			if oh.Aux16&ObjFlagHasExt != 0 {
				h.scanOwn(ref, hdr, v)
				continue
			}
			if isMajor && oh.Aux32 != 0 && (oh.Aux32 >= uint32(len(shapeSlots)) || shapeSlots[oh.Aux32].mark != markGen) {
				h.visitRecord(RecordShape, oh.Aux32, v)
				shapeSlots = h.records[RecordShape].slots
			}
			if oh.Vals != RefNull {
				inline := false
				if is64Bit == 1 {
					inline = oh.Vals == ref+(ObjectHdrSize>>refShift)
				} else {
					inline = h.cage.addrOf(oh.Vals) == h.cage.addrOf(ref)+ObjectHdrSize
				}
				if inline {
					p := unsafe.Add(ptr, ObjectHdrSize)
					cnt := int(oh.Valn)
					for i := 0; i < cnt; i++ {
						val := *(*Value)(unsafe.Add(p, uintptr(i)*ValueSize))
						if val.IsHeapRef() {
							r := val.Ref()
							if r != RefNull {
								if is64Bit == 1 {
									cp := unsafe.Add(basePtr, uintptr(r)<<refShift)
									ch := (*Header)(cp)
									if cc := ch.Flags & ColorMask; marked&(1<<cc) == 0 {
										if fastMark && ch.Flags&FlagLargeObj == 0 {
											switch ch.Kind {
											case KindObject:
												coh := (*ObjectHeader)(cp)
												if coh.Aux16&ObjFlagHasExt == 0 {
													sz := uint64(ObjectHdrSize) + uint64(coh.InlineCap)*ValueSize
													ch.Flags = (ch.Flags &^ (ColorMask | FlagLogged)) | liveColor
													if scanning {
														h.noteStart(r)
													}
													off := (uintptr(r) << refShift) & BlockMask
													bh := (*blockHeader)(unsafe.Add(cp, -int(off)))
													if (off&127)+uintptr(sz) <= 128 {
														bh.lineMarks[off>>7] |= lineMark
													} else {
														for l, last := int(off>>7), int((off+uintptr(sz)-1)>>7); l <= last; l++ {
															bh.lineMarks[l] |= lineMark
														}
													}
													addLiveBytes += sz
													addLiveCount++
													h.worklist = append(h.worklist, r)
													continue
												}
											case KindArray:
												cah := (*ArrayHeader)(cp)
												sz := uint64(ArrayHdrSize) + uint64(cah.InlineCap)*ValueSize
												ch.Flags = (ch.Flags &^ (ColorMask | FlagLogged)) | liveColor
												if scanning {
													h.noteStart(r)
												}
												off := (uintptr(r) << refShift) & BlockMask
												bh := (*blockHeader)(unsafe.Add(cp, -int(off)))
												if (off&127)+uintptr(sz) <= 128 {
													bh.lineMarks[off>>7] |= lineMark
												} else {
													for l, last := int(off>>7), int((off+uintptr(sz)-1)>>7); l <= last; l++ {
														bh.lineMarks[l] |= lineMark
													}
												}
												addLiveBytes += sz
												addLiveCount++
												if cah.Flags&FlagHasExtern == 0 && cah.Vals == RefNull &&
													(!isMajor || cah.Aux32 == 0 || (cah.Aux32 < uint32(len(shapeSlots)) && shapeSlots[cah.Aux32].mark == markGen)) {
													if cah.Elems == RefNull {
														continue
													}
													sr := cah.Elems - (ValueArrayHdrSize >> refShift)
													if sc := (*Header)(unsafe.Add(basePtr, uintptr(sr)<<refShift)).Flags & ColorMask; marked&(1<<sc) != 0 {
														continue
													}
												}
												h.worklist = append(h.worklist, r)
												continue
											case KindFlatASCIIString:
												sz := alignUp64(uint64(StringHdrSize)+uint64((*StringHeader)(cp).ByteLen), 8)
												ch.Flags = (ch.Flags &^ (ColorMask | FlagLogged)) | liveColor
												if scanning {
													h.noteStart(r)
												}
												off := (uintptr(r) << refShift) & BlockMask
												bh := (*blockHeader)(unsafe.Add(cp, -int(off)))
												if (off&127)+uintptr(sz) <= 128 {
													bh.lineMarks[off>>7] |= lineMark
												} else {
													for l, last := int(off>>7), int((off+uintptr(sz)-1)>>7); l <= last; l++ {
														bh.lineMarks[l] |= lineMark
													}
												}
												addLiveBytes += sz
												addLiveCount++
												continue
											}
										}
										h.visit(r, v)
									}
								} else {
									c := h.Header(r).Flags & ColorMask
									if marked&(1<<c) == 0 {
										h.visit(r, v)
									}
								}
							}
						} else if val.IsRecordNumber() && isMajor {
							tbl, id := val.Record()
							h.visitRecord(tbl, id, v)
						}
					}
				} else {
					h.scanObjectVals(ref, oh, ObjectHdrSize, v)
				}
			}

		case KindArray:
			ah := (*ArrayHeader)(ptr)
			if isMajor && ah.Aux32 != 0 && (ah.Aux32 >= uint32(len(shapeSlots)) || shapeSlots[ah.Aux32].mark != markGen) {
				h.visitRecord(RecordShape, ah.Aux32, v)
				shapeSlots = h.records[RecordShape].slots
			}
			if ah.Vals != RefNull {
				h.scanObjectVals(ref, &ah.ObjectHeader, ArrayHdrSize, v)
			}
			if ah.Elems != RefNull {
				var storeRef Ref
				if is64Bit == 1 {
					storeRef = ah.Elems - (ValueArrayHdrSize >> refShift)
					if cc := (*Header)(unsafe.Add(basePtr, uintptr(storeRef)<<refShift)).Flags & ColorMask; marked&(1<<cc) == 0 {
						markSlow(storeRef)
					}
				} else {
					storeRef = h.cage.refOf(h.cage.addrOf(ah.Elems) - ValueArrayHdrSize)
					c := h.Header(storeRef).Flags & ColorMask
					if marked&(1<<c) == 0 {
						h.visit(storeRef, v)
					}
				}
			}

		case KindValueArray, KindPropStore:
			va := (*ValueArrayHeader)(ptr)
			if isMajor && va.IsCarded() {
				h.clearCards(ref, va.AllocCap)
			}
			base := unsafe.Add(ptr, ValueArrayHdrSize)
			cnt := va.InitLen
			if cnt > stepLargeArray && v.stepping {
				h.steps.large = append(h.steps.large, arrayScan{ref: ref})
				continue
			}
			for i := uint32(0); i < cnt; i++ {
				val := *(*Value)(unsafe.Add(base, uintptr(i)*ValueSize))
				if val.IsHeapRef() {
					r := val.Ref()
					if r != RefNull {
						if is64Bit == 1 {
							if cc := (*Header)(unsafe.Add(basePtr, uintptr(r)<<refShift)).Flags & ColorMask; marked&(1<<cc) == 0 {
								markSlow(r)
							}
						} else {
							c := h.Header(r).Flags & ColorMask
							if marked&(1<<c) == 0 {
								h.visit(r, v)
							}
						}
					}
				} else if cnt-i > numbersLeast && val.IsNumber() {
					i += uint32(numbersFrom(unsafe.Add(base, uintptr(i+1)*ValueSize), int(cnt-i-1)))
				}
			}

		case KindFunction:
			fn := (*FunctionHeader)(ptr)
			if isMajor {
				if fn.Aux32 != 0 {
					h.visitRecord(RecordShape, fn.Aux32, v)
				}
				if fn.Realm != 0 {
					h.visitRecord(RecordRealm, fn.Realm, v)
				}
				if fn.Template != 0 {
					h.visitRecord(RecordTemplate, fn.Template, v)
				}
			}
			capCount := FunctionCaptures(fn.FuncFlags, fn.Extra16)
			capBytes := uintptr(FunctionCaptureBytes(fn.FuncFlags, fn.Extra16))
			if fn.Vals != RefNull {
				h.scanObjectVals(ref, &fn.ObjectHeader, FunctionHdrSize+capBytes, v)
			}
			if fn.Elems != RefNull {
				storeRef := h.cage.refOf(h.cage.addrOf(fn.Elems) - ValueArrayHdrSize)
				c := h.Header(storeRef).Flags & ColorMask
				if marked&(1<<c) == 0 {
					h.visit(storeRef, v)
				}
			}
			base := unsafe.Add(ptr, FunctionHdrSize)
			for i, n := uintptr(1), uintptr(FunctionValues(fn.FuncFlags, fn.Extra16)); i <= n; i++ {
				v.VisitValue(*(*Value)(unsafe.Add(base, capBytes-i*ValueSize)))
			}
			for i := 0; i < capCount; i++ {
				capRef := *(*Ref)(unsafe.Add(base, uintptr(i)*CaptureRefSize))
				if capRef != RefNull {
					c := h.Header(capRef).Flags & ColorMask
					if marked&(1<<c) == 0 {
						h.visit(capRef, v)
					}
				}
			}

		case KindCell:
			c := (*CellHeader)(ptr)
			if c.Aux16&CellOpen == 0 && c.Value.IsHeapRef() {
				r := c.Value.Ref()
				if r != RefNull {
					col := h.Header(r).Flags & ColorMask
					if marked&(1<<col) == 0 {
						h.visit(r, v)
					}
				}
			}

		case KindConsString, KindThinString:
			cs := (*ConsStringObj)(ptr)
			if fastMark {
				// A rope built a piece at a time is a chain of nodes, each with a
				// piece: they are marked here, one after another, not by visit and
				// the worklist.
				for {
					next := RefNull
					for _, r := range [2]Ref{cs.Left, cs.Right} {
						if r == RefNull {
							continue
						}
						cp := unsafe.Add(basePtr, uintptr(r)<<refShift)
						ch := (*Header)(cp)
						if marked&(1<<(ch.Flags&ColorMask)) != 0 {
							continue
						}
						if ch.Kind != KindConsString {
							markSlow(r)
							continue
						}
						ch.Flags = (ch.Flags &^ (ColorMask | FlagLogged)) | liveColor
						if scanning {
							h.noteStart(r)
						}
						off := (uintptr(r) << refShift) & BlockMask
						bh := (*blockHeader)(unsafe.Add(cp, -int(off)))
						bh.lineMarks[off>>LineShift] |= lineMark
						bh.lineMarks[(off+ConsStringSize-1)>>LineShift] |= lineMark
						addLiveBytes += ConsStringSize
						addLiveCount++
						if next != RefNull {
							h.worklist = append(h.worklist, next)
						}
						next = r
					}
					if next == RefNull {
						break
					}
					if left == 0 {
						h.worklist = append(h.worklist, next)
						break
					}
					left--
					cs = (*ConsStringObj)(unsafe.Add(basePtr, uintptr(next)<<refShift))
				}
				continue
			}
			if cs.Left != RefNull {
				col := h.Header(cs.Left).Flags & ColorMask
				if marked&(1<<col) == 0 {
					h.visit(cs.Left, v)
				}
			}
			if cs.Right != RefNull {
				col := h.Header(cs.Right).Flags & ColorMask
				if marked&(1<<col) == 0 {
					h.visit(cs.Right, v)
				}
			}

		default:
			h.scanOwn(ref, hdr, v)
		}
	}
	v.liveBytes += addLiveBytes
	v.liveCount += addLiveCount
	if v.budget != 0 {
		v.budget = left + 1
	}
}

func (h *Heap) scanObjectVals(objRef Ref, oh *ObjectHeader, hdrSize uintptr, v *Visitor) {
	if oh.Vals == RefNull {
		return
	}
	valsAddr := h.cage.addrOf(oh.Vals)
	objAddr := h.cage.addrOf(objRef)
	if valsAddr == objAddr+hdrSize {
		// Inline property slots.
		p := h.cage.ptrAt(oh.Vals)
		n := int(oh.Valn)
		for i := 0; i < n; i++ {
			val := *(*Value)(unsafe.Add(p, uintptr(i)*ValueSize))
			v.VisitValue(val)
		}
		return
	}
	// Out-of-line PropStore: owner marks the PropStore directly (not pushed to
	// worklist) and scans its initialized slots.
	storeRef := h.cage.refOf(valsAddr - ValueArrayHdrSize)
	storeHdr := h.ValueArrayHeader(storeRef)
	if v.remembered != nil {
		v.remembered.table(storeRef)
		return
	}
	if v.onVisitRef != nil {
		// Verifier mode: record storeRef as reachable and scan its slots.
		v.onVisitRef(storeRef)
	} else {
		sc := storeHdr.Flags & ColorMask
		if sc != h.liveColor && sc != ColorImmortal && sc != h.alsoLive {
			storeHdr.Flags = (storeHdr.Flags &^ (ColorMask | FlagLogged)) | h.liveColor
			if h.goStack.on {
				h.noteStart(storeRef)
			}
			sz := h.AllocSize(storeRef)
			h.markLines(storeRef, &storeHdr.Header, sz)
			v.liveBytes += sz
			v.liveCount++
		}
		if v.isMajor && storeHdr.IsCarded() {
			h.clearCards(storeRef, storeHdr.AllocCap)
		}
	}
	n := storeHdr.InitLen
	base := h.cage.ptrAt(oh.Vals)
	marks := v.onVisitRef == nil && !h.lists()
	for i := uint32(0); i < n; i++ {
		val := *(*Value)(unsafe.Add(base, uintptr(i)*ValueSize))
		if marks && val.IsHeapRef() {
			// Most are marked, or old, by now.
			r := val.Ref()
			if r == RefNull || v.skipsOld && h.inOldBlock(r) || h.isLiveHeader(h.Header(r)) {
				continue
			}
		}
		v.VisitValue(val)
	}
}

func (h *Heap) scan(ref Ref, v *Visitor) {
	hdr := h.Header(ref)

	if hdr.HasExtern() {
		if s := h.externOf(ref, hdr); s != nil {
			v.payloads += s.bytes
			if p, ok := s.Data.(Payload); ok && !(v.remembered != nil && v.remembered.payloads[dataOf(p)]) {
				p.TracePayload(v)
			}
		}
	}

	h.scanOwn(ref, hdr, v)
}

// scanOwn is scan but for the payload, for who has traced that.
func (h *Heap) scanOwn(ref Ref, hdr *Header, v *Visitor) {
	switch hdr.Kind {
	case KindObject:
		oh := h.ObjectHeader(ref)
		if v.isMajor && oh.Aux32 != 0 {
			v.VisitRecord(RecordShape, oh.Aux32)
		}
		if oh.Aux16&ObjFlagHasExt != 0 {
			ex := h.ExoticHeader(ref)
			h.scanObjectVals(ref, &ex.ObjectHeader, ExoticHdrSize, v)
			if ex.Elems != RefNull {
				storeRef := h.cage.refOf(h.cage.addrOf(ex.Elems) - ValueArrayHdrSize)
				v.VisitRef(storeRef)
			}
		} else {
			h.scanObjectVals(ref, oh, ObjectHdrSize, v)
		}

	case KindArray:
		ah := h.ArrayHeader(ref)
		if v.isMajor && ah.Aux32 != 0 {
			v.VisitRecord(RecordShape, ah.Aux32)
		}
		h.scanObjectVals(ref, &ah.ObjectHeader, ArrayHdrSize, v)
		if ah.Elems != RefNull {
			storeRef := h.cage.refOf(h.cage.addrOf(ah.Elems) - ValueArrayHdrSize)
			v.VisitRef(storeRef)
		}

	case KindExotic:
		ex := h.ExoticHeader(ref)
		if v.isMajor && ex.Aux32 != 0 {
			v.VisitRecord(RecordShape, ex.Aux32)
		}
		h.scanObjectVals(ref, &ex.ObjectHeader, ExoticHdrSize, v)
		if ex.Elems != RefNull {
			storeRef := h.cage.refOf(h.cage.addrOf(ex.Elems) - ValueArrayHdrSize)
			v.VisitRef(storeRef)
		}

	case KindFunction:
		fn := h.FunctionHeader(ref)
		if v.isMajor {
			if fn.Aux32 != 0 {
				v.VisitRecord(RecordShape, fn.Aux32)
			}
			if fn.Realm != 0 {
				v.VisitRecord(RecordRealm, fn.Realm)
			}
			if fn.Template != 0 {
				v.VisitRecord(RecordTemplate, fn.Template)
			}
		}
		capBytes := FunctionCaptureBytes(fn.FuncFlags, fn.Extra16)
		h.scanObjectVals(ref, &fn.ObjectHeader, FunctionHdrSize+uintptr(capBytes), v)
		if fn.Elems != RefNull {
			storeRef := h.cage.refOf(h.cage.addrOf(fn.Elems) - ValueArrayHdrSize)
			v.VisitRef(storeRef)
		}
		capCount := FunctionCaptures(fn.FuncFlags, fn.Extra16)
		base := unsafe.Add(h.cage.ptrAt(ref), FunctionHdrSize)
		for i, n := uintptr(1), uintptr(FunctionValues(fn.FuncFlags, fn.Extra16)); i <= n; i++ {
			v.VisitValue(*(*Value)(unsafe.Add(base, uintptr(capBytes)-i*ValueSize)))
		}
		for i := 0; i < capCount; i++ {
			capRef := *(*Ref)(unsafe.Add(base, uintptr(i)*CaptureRefSize))
			v.VisitRef(capRef)
		}

	case KindValueArray, KindPropStore:
		va := h.ValueArrayHeader(ref)
		if v.isMajor && va.IsCarded() && v.onVisitRef == nil {
			h.clearCards(ref, va.AllocCap)
		}
		base := unsafe.Add(h.cage.ptrAt(ref), ValueArrayHdrSize)
		n := va.InitLen
		for i := uint32(0); i < n; i++ {
			val := *(*Value)(unsafe.Add(base, uintptr(i)*ValueSize))
			v.VisitValue(val)
		}

	case KindCell:
		c := h.CellHeader(ref)
		if c.Aux16&CellOpen == 0 {
			v.VisitValue(c.Value)
		}

	case KindAccessor:
		acc := (*AccessorObj)(h.cage.ptrAt(ref))
		v.VisitRef(acc.Getter)
		v.VisitRef(acc.Setter)

	case KindSymbol:
		sym := (*SymbolObj)(h.cage.ptrAt(ref))
		if sym.Atom != 0 {
			v.VisitAtom(sym.Atom)
		}
		if sym.Desc != RefNull {
			v.VisitRef(sym.Desc)
		}

	case KindRecordWord:
		rw := (*RecordWordObj)(h.cage.ptrAt(ref))
		base := unsafe.Add(h.cage.ptrAt(ref), RecordWordHdrSize)
		for i := uint16(0); i < rw.Aux16; i++ {
			v.VisitValue(*(*Value)(unsafe.Add(base, uintptr(i)*ValueSize)))
		}

	case KindFlatUTF8String:
		units16 := *(*Ref)(unsafe.Add(h.cage.ptrAt(ref), StringHdrSize))
		v.VisitRef(units16)

	case KindConsString, KindThinString:
		cs := (*ConsStringObj)(h.cage.ptrAt(ref))
		v.VisitRef(cs.Left)
		v.VisitRef(cs.Right)

	case KindExternString:
		es := (*ExternStringObj)(h.cage.ptrAt(ref))
		v.VisitRef(es.Units16)

	case KindSliceString:
		ss := (*SliceStringObj)(h.cage.ptrAt(ref))
		v.VisitRef(ss.Parent)
		v.VisitRef(ss.Units16)

	case KindFlatASCIIString, KindRawArray, KindHeapBigInt, KindEphemeronTable:
		// Leaves or handled by ephemeron loop.

	default:
		if hdr.Kind.IsExoticKind() {
			ex := h.ExoticHeader(ref)
			if v.isMajor && ex.Aux32 != 0 {
				v.VisitRecord(RecordShape, ex.Aux32)
			}
			h.scanObjectVals(ref, &ex.ObjectHeader, ExoticHdrSize, v)
			if ex.Elems != RefNull {
				storeRef := h.cage.refOf(h.cage.addrOf(ex.Elems) - ValueArrayHdrSize)
				v.VisitRef(storeRef)
			}
			return
		}
		if h.TraceCustom != nil {
			h.TraceCustom(ref, hdr.Kind, v)
		}
	}
}

func (h *Heap) scanCardedValueArray(store Ref, v *Visitor) {
	va := h.ValueArrayHeader(store)
	initLen := va.InitLen
	if initLen == 0 {
		return
	}
	cards := h.cardBytes(store, va.AllocCap)
	base := unsafe.Add(h.cage.ptrAt(store), ValueArrayHdrSize)
	for byteIdx, b := range cards {
		if b == 0 {
			continue
		}
		for bit := uint32(0); bit < 8; bit++ {
			if b&(1<<bit) == 0 {
				continue
			}
			cardIdx := uint32(byteIdx)*8 + bit
			start := cardIdx << CardShift
			if start >= initLen {
				return
			}
			h.stats.CardsScanned++
			end := start + CardSlots
			if end > initLen {
				end = initLen
			}
			for i := start; i < end; i++ {
				val := *(*Value)(unsafe.Add(base, uintptr(i)*ValueSize))
				v.VisitValue(val)
			}
		}
	}
}

func (h *Heap) processEphemerons(v *Visitor, remEphemerons []Ref) {
	// Loop to fixed point: whenever a live key reveals a newly marked value,
	// drain the worklist and re-check ephemeron tables until no new edges fire.
	for {
		beforeWork := len(h.worklist)
		beforeEph := len(h.ephemerons)
		discovered := false

		// 1. Newly marked tables (all pairs [0, InitLen/2)).
		for _, tbl := range h.ephemerons {
			if h.steps.on && v.isMajor {
				discovered = h.scanPairs(tbl, v, 0, ^uint32(0)) || discovered
			} else if h.scanEphemeronAllPairs(tbl, v) {
				discovered = true
			}
		}
		// 2. Old tables from remSet during minor GC (dirty cards if carded, else all pairs).
		for _, tbl := range remEphemerons {
			if h.Header(tbl).IsCarded() {
				if h.scanEphemeronDirtyCards(tbl, v) {
					discovered = true
				}
			} else {
				if h.scanEphemeronAllPairs(tbl, v) {
					discovered = true
				}
			}
		}

		if !discovered && len(h.worklist) == beforeWork && len(h.ephemerons) == beforeEph {
			break
		}
		h.drainWorklist(v)
	}
}

func (h *Heap) scanEphemeronAllPairs(tbl Ref, v *Visitor) bool {
	va := h.ValueArrayHeader(tbl)
	pairs := va.InitLen / 2
	base := unsafe.Add(h.cage.ptrAt(tbl), ValueArrayHdrSize)
	progressed := false
	isLive := h.IsLive
	if v.isMajor {
		isLive = h.isLiveMajor
	}
	for i := uint32(0); i < pairs; i++ {
		k := *(*Value)(unsafe.Add(base, uintptr(2*i)*ValueSize))
		if !k.IsHeapRef() {
			continue
		}
		if isLive(k.Ref()) {
			val := *(*Value)(unsafe.Add(base, uintptr(2*i+1)*ValueSize))
			if val.IsHeapRef() && !isLive(val.Ref()) {
				v.VisitRef(val.Ref())
				progressed = true
			}
		}
	}
	return progressed
}

func (h *Heap) scanEphemeronDirtyCards(tbl Ref, v *Visitor) bool {
	va := h.ValueArrayHeader(tbl)
	initLen := va.InitLen &^ 1
	if initLen == 0 {
		return false
	}
	cards := h.cardBytes(tbl, va.AllocCap)
	base := unsafe.Add(h.cage.ptrAt(tbl), ValueArrayHdrSize)
	progressed := false
	for byteIdx, b := range cards {
		if b == 0 {
			continue
		}
		for bit := uint32(0); bit < 8; bit++ {
			if b&(1<<bit) == 0 {
				continue
			}
			cardIdx := uint32(byteIdx)*8 + bit
			start := cardIdx << CardShift
			if start >= initLen {
				return progressed
			}
			h.stats.CardsScanned++
			end := start + CardSlots
			if end > initLen {
				end = initLen
			}
			// CardSlots (64) is even, so every (2*i, 2*i+1) pair stays within one card.
			for slot := start; slot+1 < end; slot += 2 {
				k := *(*Value)(unsafe.Add(base, uintptr(slot)*ValueSize))
				if !k.IsHeapRef() {
					continue
				}
				if h.IsLive(k.Ref()) {
					val := *(*Value)(unsafe.Add(base, uintptr(slot+1)*ValueSize))
					if val.IsHeapRef() && !h.IsLive(val.Ref()) {
						v.VisitRef(val.Ref())
						progressed = true
					}
				}
			}
		}
	}
	return progressed
}

func (h *Heap) clearDeadEphemerons(tables []Ref, dirtyOnly bool, isLive func(Ref) bool) {
	for _, tbl := range tables {
		va := h.ValueArrayHeader(tbl)
		initLen := va.InitLen &^ 1
		if initLen == 0 {
			continue
		}
		base := unsafe.Add(h.cage.ptrAt(tbl), ValueArrayHdrSize)
		if dirtyOnly && va.IsCarded() {
			cards := h.cardBytes(tbl, va.AllocCap)
			for byteIdx, b := range cards {
				if b == 0 {
					continue
				}
				for bit := uint32(0); bit < 8; bit++ {
					if b&(1<<bit) == 0 {
						continue
					}
					cardIdx := uint32(byteIdx)*8 + bit
					start := cardIdx << CardShift
					if start >= initLen {
						break
					}
					end := start + CardSlots
					if end > initLen {
						end = initLen
					}
					for slot := start; slot+1 < end; slot += 2 {
						kp := (*Value)(unsafe.Add(base, uintptr(slot)*ValueSize))
						if kp.IsHeapRef() && !isLive(kp.Ref()) {
							*kp = DeletedKey
							*(*Value)(unsafe.Add(base, uintptr(slot+1)*ValueSize)) = DeletedKey
						}
					}
				}
			}
			continue
		}
		settled := h.steps.settled[tbl] // by the mark in steps that has ended
		if dirtyOnly || h.steps.on {
			settled = nil
		}
		for slot := uint32(0); slot+1 < initLen; slot += 2 {
			if card := slot >> CardShift; slot%CardSlots == 0 && int(card/64) < len(settled) && settled[card/64]&(1<<(card%64)) != 0 {
				slot += CardSlots - 2
				continue
			}
			kp := (*Value)(unsafe.Add(base, uintptr(slot)*ValueSize))
			if kp.IsHeapRef() && !isLive(kp.Ref()) {
				*kp = DeletedKey
				*(*Value)(unsafe.Add(base, uintptr(slot+1)*ValueSize)) = DeletedKey
			}
		}
	}
}

// EndCollections has the heap collect no more, whoever asks: what it is
// owned by was ended in the middle of its work, by a panic, and what is alive
// can no longer be told. It allocates on until it is closed.
func (h *Heap) EndCollections() { h.ended = true }

// CollectMinor runs the sticky-mark minor collection in the exact 5-step order
// docs/engine-heap-design.md has ("A minor collection").
func (h *Heap) CollectMinor() {
	if h.ended {
		return
	}
	h.goStack.enter()
	h.collectMinor()
}

// maxAdaptiveMinor bounds what may be allocated between two minor collections
// of a program most of whose young objects survive. Such a collection is the
// longest there is, as it traces about what was allocated: with 8 MiB, Web
// Tooling's 18 tools and Octane's programs execute 0.2 to 0.4 % more
// instructions than with 128 MiB, and their longest minor collections 30 and
// 60 % of those they did. With 4 MiB, no growth at all, Octane's Splay has
// twice the collections and up to twice the bytes that survive one, as its
// nodes have less time to die.
const maxAdaptiveMinor = 8 << 20

//go:noinline
func (h *Heap) collectMinor() {
	if h.cage.fences != nil {
		defer h.explainFaults()()
	}
	if h.busy {
		panic("heap: recursive collection")
	}
	h.reconcileConsumed()

	// On high-survival workloads where adaptive minorTrigger has grown above
	// MinorTrigger (and no VerifyMinor/Stress/observer is active), upgrade
	// straight to CollectMajor when bytesInUse is already expected to trip
	// the major threshold, avoiding a wasted minor trace. So is one where
	// records have grown enough for one, which no minor collection frees.
	stroke := !h.steps.on && !h.inSteps()
	if h.cfg.Steps.On || h.steps.on || h.steps.idle {
		h.steps.began = h.stepNow()
	}
	if stroke && !h.cfg.VerifyMinor && h.cfg.Stress == 0 && h.OnAfterMinor == nil {
		young := uint64(0)
		if h.minorTrigger > h.cfg.MinorTrigger {
			young = h.smallAllocSinceGC
		}
		if h.grownDue(young) {
			h.collectMajor()
			return
		}
	}

	h.checkNew()
	if h.rememberedDue() {
		Ran.Remembered.Add(1)
		start := h.spanNow()
		if l := h.Unremembered(); len(l) != 0 {
			lost.note(l)
			panic("heap: before a minor collection " + l[0])
		}
		h.notCounted(start)
	}
	if h.OnBeforeMinor != nil {
		h.OnBeforeMinor()
	}
	h.busy = true

	h.worklist = h.worklist[:0]
	h.ephemerons = h.ephemerons[:0]
	var remEphemerons []Ref

	v := &Visitor{h: h, isMajor: false, skipsOld: !h.lists()}
	h.beginGoStack(false)

	// Clear the stacks' and the handles' stale slots, trace the strong roots and what
	// is old and remembered.
	for _, st := range h.stacks {
		st.prepareAndTrace(v, true)
	}
	h.prepareAndTraceHandles(v, true)
	h.traceHostRoots(v)
	v.notes = h.steps.on
	if h.TraceRoots != nil {
		h.TraceRoots(v)
	}
	h.traceNewTracedRefsMinor(v)
	v.notes = false
	h.traceTouchedRecordsMinor(v)
	for _, owner := range h.remSet {
		if h.OnRememberedScan != nil {
			h.OnRememberedScan(owner)
		}
		hdr := h.Header(owner)
		switch {
		case hdr.Kind == KindEphemeronTable:
			remEphemerons = append(remEphemerons, owner)
		case (hdr.Kind == KindValueArray || hdr.Kind == KindPropStore) && hdr.IsCarded():
			h.scanCardedValueArray(owner, v)
		default:
			// What a payload's list was given since the last collection this look
			// alone is given (PassesSeen): a mark that has reached the owner is told
			// of it here, and not given the list by handOn. One that has not comes to
			// the owner yet, and is given all.
			v.notes = h.steps.on && hdr.HasExtern() && hdr.Color() == h.alsoLive
			h.scan(owner, v)
			v.notes = false
		}
	}
	h.drainWorklist(v)
	h.scanGoStack(v)
	h.drainWorklist(v)
	h.scanOwners(v, h.IsLive)

	// Tables of weak keys, until a round finds nothing.
	if len(h.ephemerons) > 0 || len(remEphemerons) > 0 {
		h.processEphemerons(v, remEphemerons)
	}

	// The verifier looks before the dead entries of weak tables are cleared.
	if h.cfg.VerifyMinor {
		Ran.VerifyMinor.Add(1)
		h.VerifyMinor()
	}
	if h.steps.on {
		h.handOn()
	}
	h.clearDeadEphemerons(h.ephemerons, false, h.isLiveMinor)
	h.clearDeadEphemerons(remEphemerons, true, h.isLiveMinor)
	h.sweepTouchedRecordsMinor()
	h.clearNewTracedRefs()
	for _, fn := range h.weakSweepers {
		fn(false, h.isLiveMinor)
	}
	if h.TraceWeak != nil {
		h.TraceWeak(false, h.isLiveMinor)
	}
	if h.profiles != nil {
		h.profileSweep(false)
	}

	// Let go of the payloads and large objects that died young; those that live
	// are old from here on.
	for _, e := range h.youngExterns {
		ref := e.owner
		if h.isLiveHeader(h.Header(ref)) {
			h.oldExterns = append(h.oldExterns, ref)
		} else {
			h.dropExtern(ref)
		}
	}
	h.youngExterns, h.replacedExterns = h.youngExterns[:0], h.replacedExterns[:0]

	warmLOS := h.warmLOS(false)
	if h.late.on {
		h.late.large, warmLOS = warmLOS, math.MaxUint64
	}
	for _, e := range h.youngLOS {
		if h.IsLive(e.ref) {
			h.oldLOS = append(h.oldLOS, e)
		} else {
			h.largeObjectBytes -= e.allocSz
			h.freeLarge(e, warmLOS)
		}
	}
	h.youngLOS = h.youngLOS[:0]

	// Nothing is remembered any more: the next store into what is old tells anew.
	for _, owner := range h.remSet {
		hdr := h.Header(owner)
		hdr.Flags &^= FlagLogged
		if hdr.IsCarded() {
			h.clearCards(owner, h.ValueArrayHeader(owner).AllocCap)
		}
	}
	h.remSet = h.remSet[:0]

	// Sweep the blocks allocated from since the last collection, and no other.
	h.curBlock = nil
	h.cursor = 0
	h.limit = 0
	h.blockEnd = 0
	h.cursorAtReconcile = 0
	if h.ovBlock != nil {
		h.ovBlock.inOverflow = false
		h.ovBlock = nil
		h.ovCursor = 0
		h.ovBlockEnd = 0
	}

	poison := h.poisons()
	if h.lists() {
		h.poisonDead(false)
	}
	h.endGoStack()
	decommittedAny := false
	// Keep one minor-trigger's worth of empty blocks committed across minor
	// cycles to avoid mprotect/MADV_DONTNEED + kernel page-fault thrashing.
	warmFreeLimit := int(max(h.minorTrigger, h.cfg.MinorTrigger) / BlockSize)
	if warmFreeLimit < ChunkSize/BlockSize {
		warmFreeLimit = ChunkSize / BlockSize
	}
	for _, blk := range h.usedSinceGCBlocks {
		h.leaveBlock(blk)
		blk.inOverflow = false
		oldMarked := blk.markedLines
		marked, _ := blk.sweepLines(poison)
		blk.markedLines = marked
		h.occupiedLineBytes -= uint64(oldMarked) * LineSize
		h.occupiedLineBytes += uint64(marked) * LineSize

		switch blk.state {
		case blockFree:
			blk.chunk.usedBlks--
			if h.fenceBlock(blk) {
				break
			}
			if blk.chunk.usedBlks == 0 && !h.late.on && len(h.freeBlocks)+h.unmadeBlocks() >= warmFreeLimit {
				if h.cage.decommitChunk(blk.chunk) {
					decommittedAny = true
				} else {
					h.freeBlocks = append(h.freeBlocks, blk)
				}
			} else {
				h.freeBlocks = append(h.freeBlocks, blk)
			}
		case blockRecyclable:
			h.recyclableBlocks = append(h.recyclableBlocks, blk)
		default:
			if h.gapped {
				h.recyclableBlocks = append(h.recyclableBlocks, blk)
				break
			}
			h.fullBlocks = append(h.fullBlocks, blk)
		}
	}
	h.usedSinceGCBlocks = h.usedSinceGCBlocks[:0]

	if h.late.on && h.giveBackLate() {
		decommittedAny = true
	}
	if decommittedAny {
		h.pruneFreeBlocksFromDecommitted()
	}
	h.cage.unfence(h.cage.fences.keepsFenced())

	// The next collection's goals: the nursery follows what survives, and the
	// limits what is in use.
	allocThisMinor := h.allocSinceMinor
	if h.cfg.MinorTrigger > 0 && allocThisMinor > 0 {
		if h.steps.on {
			// What a step's minor collection keeps says little of the program.
			h.steps.alloc += allocThisMinor
			h.steps.kept += v.liveBytes - v.promoted
		} else if v.liveBytes*2 >= allocThisMinor {
			// High survival (>=50%, e.g. anti-generational Splay): grow minor
			// trigger up to the live working set (and maxAdaptiveMinor) so we
			// upgrade straight to major GC instead of running wasted high-
			// survival minor cycles before every major collection.
			next := h.minorTrigger * 2
			capBytes := h.lastInUse()
			if capBytes < h.cfg.MinorTrigger {
				capBytes = h.cfg.MinorTrigger
			}
			if capBytes > maxAdaptiveMinor {
				capBytes = maxAdaptiveMinor
			}
			if next > capBytes {
				next = capBytes
			}
			if next > h.minorTrigger {
				h.minorTrigger = next
			}
		} else if v.liveBytes*4 < allocThisMinor {
			// Generational workload (<25% survival): keep nursery small for L2 cache.
			h.minorTrigger = h.cfg.MinorTrigger
		}
	}
	h.smallAllocSinceGC = 0
	h.allocSinceMinor = 0
	h.gcDue = false
	h.stats.MinorGCs++
	h.stats.MinorSurvivorBytes += v.liveBytes
	h.busy = false
	h.reconcileLimit()

	h.hostRoots.payloads = h.externs.goBytes
	h.noteGrown()
	h.maybeScheduleBackgroundGoGC()
	h.tellLate()

	if h.cfg.VerifyHeap {
		Ran.VerifyHeap.Add(1)
		h.VerifyHeap()
	}
	if h.OnAfterMinor != nil {
		h.OnAfterMinor(h.MemoryStats())
	}
	h.noteNames()

	if h.steps.on {
		if !h.steps.hold {
			h.afterMinor()
		}
		return
	}

	if h.grownDue(0) || h.lookDue() || h.stepsTest() {
		if h.inStepsAfter(h.stepNow() - h.steps.began) {
			h.openMark()
			h.firstStep()
			return
		}
		if h.cfg.Stress != 0 {
			// The next safepoint's, which this one's minor collection is
			// not to become: what no minor collection frees is not kept
			// for as long as the stress lasts.
			h.RequestMajorGC()
			return
		}
		h.collectMajor()
	}
}

// tellFreed tells Go's pace what a major collection has freed on Go's heap, which had
// was on it before. All of that was alive to Go's last cycle, or came since, and the
// goal it set for the next is higher by twice as much: the pace reckons it anew, for all
// heaps of the process, and asks for a cycle where Go's heap is past it (gopace's
// Dropped). A program that makes its functions of a text, each with a syntax tree that
// only a major collection frees, had 400 MB found alive where 250 were.
//
// What the minor collections between the opening of a mark in steps and its end let go
// of is not told: it is of young objects, most of it made since Go's last cycle, so
// that Go's goal does not have it.
//
// Nor is what Go's memory names still (HeldStill), before it is let go of.
func (h *Heap) tellFreed(was uint64) {
	freed := was - min(was, h.onGo())
	freed -= min(freed, h.lateRecords.added)
	h.lateRecords.added = 0
	if freed != 0 {
		h.tellGo(freed)
	}
}

// tellGo tells Go's pace that n bytes on its heap have died.
func (h *Heap) tellGo(n uint64) {
	if h.cfg.GoDropped != nil {
		h.cfg.GoDropped(n)
	} else {
		h.goPace.Dropped(n)
	}
}

// onGo is what the heap has on Go's.
func (h *Heap) onGo() uint64 { return h.externs.goBytes + h.recordBytes + h.recordSide }

// CollectAll is CollectMajor where little is expected to be allocated for a
// while: what the heap keeps of the system's memory for that goes back to it,
// and the nursery is as small as at first. Go's collector is told what it kept
// on Go's heap, and runs, on a goroutine of its own, if that was much of it; what
// it frees goes back to the system as well.
func (h *Heap) CollectAll() {
	onGo := h.onGo()
	h.minorTrigger = h.cfg.MinorTrigger
	h.givingBack = true
	h.CollectMajor()
	h.givingBack, h.majorInTurn = false, false
	if h.ended {
		return
	}
	dead := uint64(0)
	if now := h.onGo(); now < onGo {
		dead = onGo - now
	}
	h.giveBack(dead)
}

// giveBack is the end of CollectAll, dead the bytes that went on Go's heap.
func (h *Heap) giveBack(dead uint64) {
	h.stats.GivenBack++
	h.givenBack.made, h.givenBack.onGo = h.TotalAllocatedBytes(), h.onGo()
	if dead += h.trimTables(); dead != 0 {
		gopace.GivenBack(dead)
	}
}

// room is the bytes that a list has.
func room[T any](l []T) uint64 {
	var one T
	return uint64(cap(l)) * uint64(unsafe.Sizeof(one))
}

// listBytes is what the collector keeps on Go's heap for itself: more with marks in
// steps, which have lists of their own.
func (h *Heap) listBytes() uint64 {
	m, s := &h.steps, &h.goStack
	return room(h.remSet) + room(h.worklist) + room(h.recordWorklist) + room(h.touchedRecords) +
		room(h.deadRecords) + room(h.ephemerons) + room(h.loose) + room(h.youngExterns) + room(h.oldExterns) +
		room(m.work) + room(m.records) + room(m.ephemerons) + room(m.large) + room(m.tables) + room(m.walks) + room(m.noted) +
		room(m.starts) + room(m.externs) +
		room(s.words) + room(s.open) + room(s.found) + room(s.pointers) + room(s.owned) + room(s.near) + room(s.starts) +
		room(s.before) + room(s.young) + room(s.blocks) + room(s.youngAt) + room(s.first) + room(s.next) + room(s.los)
}

// trimTables lets go of what the heap's tables on Go's heap have room for that
// nothing needs, after a major collection: they grow with the most that was
// alive, to a twentieth of it. It returns their bytes.
func (h *Heap) trimTables() (dead uint64) {
	const least = 1 << 10 // entries, not worth making again
	dead = h.externs.trim()
	if n := cap(h.worklist); n > least {
		dead += uint64(n) * 4
		h.worklist = nil
	}
	if n := cap(h.remSet); n > least {
		dead += uint64(n) * 4
		h.remSet = nil
	}
	if n := cap(h.ephemerons); n > least {
		dead += uint64(n) * 4
		h.ephemerons = nil
	}
	if m := &h.steps; !m.on { // else they are a mark's under way
		dead += trimList(&m.work, least) + trimList(&m.records, least) + trimList(&m.ephemerons, least) + trimList(&m.large, least) +
			trimList(&m.tables, least) + trimList(&m.noted, least) + trimList(&m.externs, least)
	}
	if n, used := cap(h.handleVals), len(h.handleVals); n > least && n > 2*used {
		dead += uint64(n-used) * ValueSize
		h.handleVals = slices.Clone(h.handleVals)
	}
	for _, ch := range h.cage.chunks {
		for _, blk := range ch.blocks {
			// The holes of a block whose small objects died one by one.
			if n, used := cap(blk.holes), len(blk.holes); n > 2*max(used, len(blk.holeBuf)) {
				dead += uint64(n-used) * uint64(unsafe.Sizeof(hole{}))
				blk.holes = append(blk.holeBuf[:0], blk.holes...)
			}
		}
	}
	if h.goStack.on {
		// The blocks that are committed lie within the first few of the cage, or, on
		// 32-bit systems, have the first few numbers (chunkSlots).
		// Those past them have no object, and the next collection's look has
		// room made for them again (beginGoStack).
		blocks := uintptr(0)
		for _, ch := range h.cage.chunks {
			if ch.committed {
				blocks = max(blocks, h.cage.blockOf(placeOf(h.cage.refOf(ch.base)))+ChunkSize/BlockSize)
			}
		}
		if n := int(blocks) * blockStarts; n+n/8 < len(h.goStack.starts) {
			dead += uint64(len(h.goStack.starts)-n) * 8
			h.goStack.starts = slices.Clone(h.goStack.starts[:n])
		}
	}
	return dead
}

// trimList lets go of the room of a list that is empty, if it is for more than least,
// and returns its bytes.
func trimList[T any](l *[]T, least int) (dead uint64) {
	if len(*l) == 0 && cap(*l) > least {
		dead, *l = room(*l), nil
	}
	return dead
}

// warmLOS is how much of the memory of the large objects a collection finds
// dead stays committed, for those allocated next: as much as was allocated from one
// major collection to the next, and never more than 128 MB, as with the blocks.
// A heap that marks in steps keeps twice as much, and goes by the larger of the last
// two such spans: it collects sooner, so that less was allocated since, and not evenly,
// one collection coming late for a mark that was open and the next soon after it. Of
// what is kept the pieces too small for the next object stay unused. An array that grows, or a script that makes one large string after
// another, takes again what died, where it would have the system clear fresh
// pages for every step. Most of it dies old and all at once, at a major
// collection, whatever the minor ones between free: by what was allocated since
// the last of those, most of what a major one freed went back to the system
// and was taken anew. What stays was committed before the collection too. A
// major collection right after another, for which little was allocated, goes by
// what that one said.
func (h *Heap) warmLOS(major bool) uint64 {
	taken := min(h.losTaken, 128<<20)
	warm := max(taken, h.losWarm)
	if major && (taken > h.losWarm || h.totalAllocated-h.losWarmAt >= h.cfg.MinorTrigger/2) {
		warm = taken
		if h.cfg.Steps.On {
			warm = min(2*max(taken, h.losBefore), 128<<20)
		}
		h.losWarm, h.losBefore = warm, taken
		h.losTaken, h.losWarmAt = 0, h.totalAllocated
	}
	if h.poisons() || h.nearLimit || h.givingBack || h.cage.spent {
		h.losWarm, h.losBefore = 0, 0
		return 0
	}
	return warm
}

// CollectMajor runs a full alternating-color major collection across all blocks,
// LOS spans, and external payloads.
func (h *Heap) CollectMajor() {
	if h.ended {
		return
	}
	h.goStack.enter()
	if h.steps.on {
		// The open mark is ended, and as it kept what has died since it was
		// opened, another made.
		h.steps.hold = true
		h.collectMinor()
		h.steps.hold = false
		h.minorTrigger = h.cfg.MinorTrigger
		h.collectMajor()
	}
	h.collectMajor()
}

// unmarkAll is before the marks of a major collection made at a stroke: nothing
// is marked, and nothing remembered.
func (h *Heap) unmarkAll() {
	for _, ch := range h.cage.chunks {
		if !ch.committed {
			continue
		}
		for _, blk := range ch.blocks {
			if blk.fenced {
				continue
			}
			blk.clearLineMarks()
			blk.markedLines = 0
			blk.usedSinceGC = false
			blk.inOverflow = false
		}
	}

	// Clear remembered set and any dirty cards recorded on remembered owners.
	for _, owner := range h.remSet {
		hdr := h.Header(owner)
		hdr.Flags &^= FlagLogged
		if hdr.IsCarded() {
			h.clearCards(owner, h.ValueArrayHeader(owner).AllocCap)
		}
	}
	h.remSet = h.remSet[:0]

	h.flipColor()
	h.worklist = h.worklist[:0]
	h.recordWorklist = h.recordWorklist[:0]
	h.ephemerons = h.ephemerons[:0]
	h.nextRecordMark()
	h.recordMajorActive = true
	h.beginTracedRefsMajor()
	if h.OnMajorStart != nil {
		h.OnMajorStart()
	}
	h.beginGoStack(true)
}

// nextRecordMark makes every record one that no mark has reached.
func (h *Heap) nextRecordMark() {
	h.recordMarkGen++
	if h.recordMarkGen == 0 {
		h.recordMarkGen = 1
	}
}

// markAll marks what the roots reach, and what v's lists have.
func (h *Heap) markAll(v *Visitor) {
	if !h.steps.on {
		h.hostRoots.young = reach{}
	} else if h.steps.onYoung {
		h.drainWorklist(v)
		h.youngDone(h.reached(v))
	}
	h.youngWait = true
	h.markRoots(v)
	h.drainWorklist(v)
	h.scanGoStack(v)
	h.drainWorklist(v)
	h.scanOwners(v, h.isLiveMajor)

	if len(h.ephemerons) > 0 {
		h.processEphemerons(v, nil)
	}
	before := h.reached(v)
	h.markYoung(v)
	h.drainWorklist(v)
	if len(h.ephemerons) > 0 {
		h.processEphemerons(v, nil)
	}
	h.youngWait = false
	h.hostRoots.young.add(before, h.reached(v))
	if h.TraceLast != nil {
		h.TraceLast(v, func() {
			h.drainWorklist(v)
			if len(h.ephemerons) > 0 {
				h.processEphemerons(v, nil)
			}
		})
	}
}

//go:noinline
func (h *Heap) collectMajor() {
	if h.cage.fences != nil {
		defer h.explainFaults()()
	}
	if h.busy {
		panic("heap: recursive collection")
	}
	h.reconcileConsumed()
	h.checkNew()
	wasInUse, wasOnGo := h.inUse()+h.smallAllocSinceGC, h.onGo()
	h.busy = true
	startTime, began := h.spanNow(), h.stepNow()

	// Detach active bump/overflow cursors.
	h.curBlock = nil
	h.cursor = 0
	h.limit = 0
	h.blockEnd = 0
	h.cursorAtReconcile = 0
	if h.ovBlock != nil {
		h.ovBlock.inOverflow = false
		h.ovBlock = nil
		h.ovCursor = 0
		h.ovBlockEnd = 0
	}

	clear(h.taken)

	v := &Visitor{h: h, isMajor: true}
	inSteps := h.steps.on
	if inSteps {
		h.markRest(v)
	} else {
		h.unmarkAll()
	}
	h.markAll(v)
	marked := h.stepNow() - began
	if inSteps {
		marked += h.steps.spent
		if h.lists() {
			start := h.spanNow()
			h.checkSteps()
			h.checkReached(true)
			h.notCounted(start)
		}
		h.endMark()
	}

	// Weak clearing after fixed point.
	h.clearDeadEphemerons(h.ephemerons, false, h.isLiveMajor)
	h.steps.settled = nil
	h.lateRecords.stroke = !inSteps
	h.sweepRecordsMajor()
	h.sweepTracedRefsMajor()
	for _, fn := range h.weakSweepers {
		fn(true, h.isLiveMajor)
	}
	h.lateRecords.stroke = false
	if h.TraceWeak != nil {
		h.TraceWeak(true, h.isLiveMajor)
	}
	if h.profiles != nil {
		h.profileSweep(true)
	}
	h.recordMajorActive = false

	h.sweepExterns()

	// Release dead LOS spans across both young and old lists, and keep as many
	// of them committed as are likely wanted.
	if f := h.cage.fences; f != nil && h.cage.spent {
		h.cage.unfence(0)
		f.off = true
		defer func() { f.off = false }()
	}
	warmLOS := h.warmLOS(true)
	keepLOS, aside := warmLOS, !inSteps && h.givesBackAside()
	if h.late.on = inSteps && h.givesBackLate(); h.late.on || aside {
		h.late.large, warmLOS = warmLOS, math.MaxUint64
	} else {
		h.cage.trimWarm(warmLOS)
	}
	liveLOS := h.oldLOS[:0]
	for _, e := range h.oldLOS {
		if h.isLiveMajor(e.ref) {
			liveLOS = append(liveLOS, e)
		} else {
			h.largeObjectBytes -= e.allocSz
			h.freeLarge(e, warmLOS)
		}
	}
	for _, e := range h.youngLOS {
		if h.isLiveMajor(e.ref) {
			liveLOS = append(liveLOS, e)
		} else {
			h.largeObjectBytes -= e.allocSz
			h.freeLarge(e, warmLOS)
		}
	}
	h.oldLOS = liveLOS
	h.youngLOS = h.youngLOS[:0]
	if aside {
		h.cage.trimAside(keepLOS)
	}

	// Sweep all blocks across all committed chunks and decommit empty chunks.
	h.freeBlocks = h.freeBlocks[:0]
	h.recyclableBlocks = h.recyclableBlocks[:0]
	h.fullBlocks = h.fullBlocks[:0]
	h.usedSinceGCBlocks = h.usedSinceGCBlocks[:0]
	h.occupiedLineBytes = 0

	poison := h.poisons()
	if h.lists() {
		h.poisonDead(true)
	}
	h.endGoStack()
	// Keep a warm reserve of empty blocks committed across major cycles where
	// the process is not near the limit set for Go's memory, sized to the next
	// cycle's headroom (2*liveBytes, capped at 128 MiB) so steady-state
	// allocation workloads (e.g. Splay) do not thrash mprotect/madvise and
	// kernel page faults.
	warmFreeLimit := 0
	if !h.cage.spent && !h.nearLimit && (!h.steps.idle || h.keepsWarm()) {
		warmFreeLimit = int(h.minorTrigger / BlockSize)
		if liveBlks := int((v.liveBytes * 2) / BlockSize); liveBlks > warmFreeLimit && !h.givingBack {
			warmFreeLimit = liveBlks
		}
		const maxWarmBlks = (128 << 20) / BlockSize
		if warmFreeLimit > maxWarmBlks {
			warmFreeLimit = maxWarmBlks
		}
		if warmFreeLimit < ChunkSize/BlockSize {
			warmFreeLimit = ChunkSize / BlockSize
		}
	}
	h.late.blocks = warmFreeLimit
	// Snapshot chunk slice because 32-bit decommitChunk removes unmapped chunks.
	chunks := make([]*cageChunk, len(h.cage.chunks))
	copy(chunks, h.cage.chunks)

	for _, ch := range chunks {
		if !ch.committed {
			continue
		}
		ch.usedBlks = 0
		for _, blk := range ch.blocks {
			if blk.fenced {
				continue
			}
			wasFree := blk.state == blockFree
			marked, _ := blk.sweepLines(poison)
			blk.markedLines = marked
			if marked == 0 {
				blk.state = blockFree
				if !wasFree {
					h.fenceBlock(blk)
				}
				continue
			}
			ch.usedBlks++
			h.occupiedLineBytes += uint64(marked) * LineSize
			if blk.state == blockRecyclable {
				h.recyclableBlocks = append(h.recyclableBlocks, blk)
			} else {
				h.fullBlocks = append(h.fullBlocks, blk)
			}
		}
		if ch.usedBlks == 0 && !h.cage.fences.holds() {
			if h.late.on || len(h.freeBlocks) < warmFreeLimit || !h.cage.decommitChunk(ch) {
				h.freeBlocks = append(h.freeBlocks, ch.blocks...)
			}
		} else {
			for _, blk := range ch.blocks {
				if blk.state == blockFree && !blk.fenced {
					h.freeBlocks = append(h.freeBlocks, blk)
				}
			}
		}
	}
	h.cage.unfence(h.cage.fences.keepsFenced())

	if h.gapped = h.gapsWanted(v.liveBytes-min(v.liveBytes, h.largeObjectBytes), h.occupiedLineBytes); h.gapped {
		h.fillGaps()
	}

	if h.cage.spent {
		// The reserve is whole again where twice of it is free: a script
		// at the edge would else collect at every safepoint and go on.
		free := h.cage.free()
		h.cage.spent = free < h.cage.reserve || h.recordsScarce() ||
			free+(uint64(len(h.freeBlocks)+h.unmadeBlocks())+h.cage.fences.waiting())*BlockSize < 2*h.cage.reserve
	}
	behind := uint64(0)
	if inSteps {
		behind = h.steps.diedBehind(wasInUse, h.lastInUse(), h.inUse())
	}
	h.noteDied(wasInUse, h.lastInUse(), h.inUse()-behind)
	h.lastMajorLiveBytes = v.liveBytes
	h.stats.LastMajorLiveCount = v.liveCount
	h.noteLeft(behind)
	h.hostRoots.held, h.hostRoots.dropped = builtRoot{majors: h.stats.MajorGCs + 1}, 0
	h.goRestLow, h.countedBefore = 0, max(h.countedBefore, wasOnGo)
	h.smallAllocSinceGC = 0
	h.allocSinceMinor = 0
	h.gcDue = false
	h.majorDue, h.markDue, h.quietDue = false, false, false
	h.stats.MajorGCs++
	h.majorEnd = time.Now()
	h.majorTook = h.spanNow() - startTime
	// One that took unusually long, since the machine had other work, is not
	// believed at once. One that took no time by a coarse clock says nothing: twice
	// what it took would be nothing for good. A turn's end makes one at a stroke
	// (turnLarge), which takes about as long as all the steps of a mark and its end.
	all := h.majorTook
	if inSteps {
		all += h.steps.spent
	}
	cost := float64(all) / float64(max(h.lastMajorInUse, 1<<20))
	if h.turnCost != 0 {
		cost = min(cost, 2*h.turnCost)
	}
	h.turnCost = cost
	if h.majorInTurn = !h.turnMajor; h.turnMajor {
		h.turnMajor = false
		h.turnTime -= h.majorTook
	}
	rest := h.stepNow() - began - marked
	if h.steps.last = inSteps; inSteps {
		rest += h.steps.spent
		marked -= h.steps.again // what a stroke would take is asked of it (stroke)
	}
	h.steps.noteCosts(marked, max(rest, 0), wasInUse, h.inUse(), h.stats.MajorGCs == 1)
	h.busy = false
	h.reconcileLimit()

	h.noteAlive()
	h.maybeScheduleBackgroundGoGC()
	if !h.givingBack { // else giveBack tells it
		h.tellFreed(wasOnGo)
		h.tellLate()
	}

	if h.cfg.VerifyHeap {
		Ran.VerifyHeap.Add(1)
		h.VerifyHeap()
	}
	if h.OnAfterMajor != nil {
		h.OnAfterMajor(h.MemoryStats())
	}
	h.noteNames()
}

func (h *Heap) pruneFreeBlocksFromDecommitted() {
	w := 0
	for _, blk := range h.freeBlocks {
		if blk.chunk.committed {
			h.freeBlocks[w] = blk
			w++
		}
	}
	clear(h.freeBlocks[w:])
	h.freeBlocks = h.freeBlocks[:w]
}
