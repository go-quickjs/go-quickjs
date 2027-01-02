package heap

import "unsafe"

// builtRoot is what something the host holds by a root, a realm, is made of.
type builtRoot struct {
	bytes, records uint64 // in all, and of its records among them
	majors         uint64 // the major collections made before
}

// Built is what had been allocated when the building of such a thing began
// (BeginBuilt).
type Built struct {
	builtRoot
	due   bool   // a collection was, as the building began
	since uint64 // what counted towards the next minor one

	// Where the lists stood of what a minor collection looks at.
	spans, externs, los, touched int
	at                           uintptr // the end of the last span
}

// built is what has been allocated so far, less what records and payloads let
// go of.
func (h *Heap) built() Built {
	h.reconcileConsumed()
	b := Built{builtRoot: builtRoot{bytes: h.smallAllocSinceGC + h.largeObjectBytes + h.externs.goBytes + h.recordBytes,
		records: h.recordBytes, majors: h.stats.MajorGCs}, due: h.gcDue, since: h.allocSinceMinor,
		spans: len(h.spans.fresh), externs: len(h.youngExterns), los: len(h.youngLOS), touched: len(h.touchedRecords)}
	if b.spans != 0 {
		b.at = h.spans.fresh[b.spans-1][1]
	}
	return b
}

// BeginBuilt is called where a realm is about to be built for the host, in a
// section without a collection, which EndBuilt ends.
func (h *Heap) BeginBuilt() Built { return h.built() }

// EndBuilt says that what has been allocated since BeginBuilt returned from is
// what root, new, holds for the host: a realm's built-in objects and their
// records, a quarter of a MiB. All of it lives until the host drops the realm,
// which only a cycle of Go's collector shows (AfterGoCycle), so that a
// collection before would mark it to free nothing of it. A host that made a
// realm for each request had paid as much for such collections as for the
// realms. So it is old from here on, as if a minor collection had just found
// it live (tenure), and counts neither towards the next one nor, for as long
// as the host holds it, as growth since the last major one.
//
// A stressed heap collects where it is told to.
func (h *Heap) EndBuilt(from Built, root *RootCell) {
	if root == nil || h.closed || h.cfg.Stress != 0 || h.steps.on {
		return
	}
	b := h.built().builtRoot
	if b.majors != from.majors || b.bytes < from.bytes || b.records < from.records {
		return
	}
	h.tenure(from)
	b.bytes -= from.bytes
	b.records -= from.records
	t := &h.hostRoots
	if t.built == nil {
		t.built = map[uint32]builtRoot{}
	}
	t.built[root.slot] = b
	t.held.majors = b.majors
	t.held.bytes += b.bytes
	t.held.records += b.records
	h.allocSinceMinor = min(h.allocSinceMinor, from.since)
	if !from.due && !h.majorDue && !t.told && h.allocSinceMinor < h.trigger() {
		h.gcDue = false
	}
	h.reconcileLimit()
}

// EndMaking says that what has been allocated so far is what the heap's runtime is made of:
// its first realm, which lives for as long as the heap does. It counts as what a major
// collection had just found alive, so that growth is measured against it, as against a
// realm that EndBuilt is told of. A heap that knew of none had no last size, and the first
// cycle of Go's, whoever it ran for, had all of the realm marked at the runtime's first
// call, to free nothing of it (cycleTells).
//
// Where a collection was made meanwhile, as in a stressed heap, it has noted that.
func (h *Heap) EndMaking() {
	t := &h.hostRoots
	if h.stats.MajorGCs != 0 || h.stats.MinorGCs != 0 || h.steps.on || h.closed {
		return
	}
	t.held = h.built().builtRoot
	t.madeThen = h.madeAll()
}

// tenure makes old what has been allocated since from, all of it alive. It is
// a minor collection whose roots are that, and which frees nothing: the marks
// are what one would leave, on it and on what it refers to that was young
// before it, and the lists that the next one goes by have none of it.
func (h *Heap) tenure(from Built) {
	h.beginGoStack(false)
	h.busy = true
	h.worklist, h.ephemerons = h.worklist[:0], h.ephemerons[:0]
	v := &Visitor{h: h, skipsOld: !h.lists()}
	liveColor := h.liveColor
	old := func(ref Ref, hdr *Header) {
		hdr.Flags = hdr.Flags&^(ColorMask|FlagLogged) | liveColor
		if h.goStack.on {
			h.noteStart(ref)
		}
	}
	for i := max(from.spans-1, 0); i < len(h.spans.fresh); i++ {
		span := h.spans.fresh[i]
		if i < from.spans {
			span[0] = from.at
		}
		h.markSpan(span)
		for at := span[0]; at < span[1]; {
			ref := h.cage.refOf(at)
			ptr := h.cage.ptrAt(ref)
			if w := *(*uint64)(ptr); w == 0 || w == poisonWord() {
				at += 8 // eachObject
				continue
			}
			hdr := (*Header)(ptr)
			old(ref, hdr)
			if fn := (*FunctionHeader)(ptr); hdr.Kind == KindFunction && fn.Vals == RefNull && fn.Elems == RefNull &&
				fn.Extra16 == 0 && fn.FuncFlags == 0 {
				// Two of three: a built-in with nothing but its payload.
				if hdr.Flags&FlagHasExtern != 0 {
					if p, ok := slotAt(&fn.Extern).Data.(Payload); ok {
						p.TracePayload(v)
					}
				}
				at += FunctionHdrSize + uintptr(fn.InlineCap)*ValueSize
				continue
			}
			switch hdr.Kind {
			case KindFlatASCIIString, KindRawArray, KindHeapBigInt:
			case KindPropStore:
				// Its object has it looked through: one of these, or one
				// from before, which is young, or was told of the store.
			default:
				h.worklist = append(h.worklist, ref)
			}
			at += uintptr(h.AllocSize(ref))
		}
	}
	for _, e := range h.youngLOS[from.los:] {
		old(e.ref, h.Header(e.ref))
		h.worklist = append(h.worklist, e.ref)
	}
	for _, rr := range h.touchedRecords[from.touched:] {
		s := &h.records[rr.table].slots[rr.id]
		if s.inUse && s.rec != nil {
			s.rec.TraceRecord(v)
		}
	}
	h.drainWorklist(v)
	h.busy = false

	// Which of what is young lives the next collection finds. It looks again
	// at what depends on that: weak references to such objects, and a table
	// whose values live with their keys.
	for _, ref := range h.ephemerons {
		h.StoreElemRange(ref, 0, h.ValueArrayHeader(ref).AllocCap)
	}
	h.ephemerons = h.ephemerons[:0]
	left, weak := h.touchedRecords[:from.touched], false
	isLive := func(ref Ref) bool {
		weak = weak || !h.IsLive(ref)
		return true
	}
	isRecordLive := func(RecordTable, uint32) bool { return true }
	for _, rr := range h.touchedRecords[from.touched:] {
		s := &h.records[rr.table].slots[rr.id]
		if weak = false; s.inUse && s.rec != nil {
			s.rec.SweepRecordWeak(false, isLive, isRecordLive)
		}
		if s.touched = weak; weak {
			left = append(left, rr)
		}
	}
	h.touchedRecords = left
	for _, e := range h.youngExterns[from.externs:] {
		h.oldExterns = append(h.oldExterns, e.owner)
	}
	h.youngExterns = h.youngExterns[:from.externs]
	h.oldLOS = append(h.oldLOS, h.youngLOS[from.los:]...)
	h.youngLOS = h.youngLOS[:from.los]
}

// markSpan marks the lines of span, a stretch of a block, all of it alive.
func (h *Heap) markSpan(span [2]uintptr) {
	if span[0] == span[1] {
		return
	}
	off := span[0] & BlockMask
	blk := (*blockHeader)(unsafe.Add(h.cage.ptrAt(h.cage.refOf(span[0])), -int(off)))
	for l, last := off>>LineShift, (off+span[1]-span[0]-1)>>LineShift; l <= last; l++ {
		blk.lineMarks[l] |= 1
	}
}
