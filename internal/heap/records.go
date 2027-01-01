package heap

import (
	"fmt"
	"slices"
	"time"
	"unsafe"
)

const numRecordTables = 5

// NoLayout is the number of a RecordShape that an object without a layout has:
// one with neither a prototype nor a property. It is no record's, so that a
// collection finds nothing by it, and not 0, which is what a cache that
// remembers no layout has for one: no cache that is empty is of any object.
const NoLayout = 1

// Record is implemented by Go-side runtime structures named by a record number
// (shapes, closure templates, realms, modules, compiled code) as specified in
// docs/engine-heap-design.md ("Records").
type Record interface {
	// TraceRecord visits all strong heap Refs, Values, Atoms, and child Record
	// numbers held by this record.
	TraceRecord(v *Visitor)
	// SweepRecordWeak removes dead weak entries (caches, transitions, protoInfo.users).
	// During minor GC, isRecordLive returns true for every in-use record. Under
	// a look ahead (Heap.Looking) both say that all is alive, and note what is
	// not: the record is to ask of each name it has, and to write nothing.
	SweepRecordWeak(isMajor bool, isLive func(Ref) bool, isRecordLive func(RecordTable, uint32) bool)
	// KillRecord zeroes all references held by the record and marks it dead
	// before its record number is returned to the free list.
	KillRecord()
}

// GoSided is a Record that Go code uses through pointers, which a scan of the
// goroutine's stack finds: GoSides calls add with where what it points to
// lies.
type GoSided interface {
	GoSides(add func(at unsafe.Pointer, size uintptr))
}

type recordSlot struct {
	rec     Record
	mark    uint32 // of a free slot, the next free one
	touched bool
	inUse   bool
	clean   bool // a look ahead found that nothing it names weakly will die (lookAhead)
	looked  bool // a look ahead has been at it, whatever has been written into it since
}

type recordRef struct {
	table RecordTable
	id    uint32
}

type recordTableState struct {
	slots    []recordSlot // slot 0 is reserved (null/none)
	freeHead uint32
	live     int
}

func newRecordTableState(room int) recordTableState {
	return recordTableState{slots: make([]recordSlot, 1, room+1)}
}

// RegisterRecord inserts rec into table, assigns it a non-zero record number,
// and places it on the touched list so the next minor collection scans it.
func (h *Heap) RegisterRecord(table RecordTable, rec Record) uint32 {
	t := &h.records[table]
	var id uint32
	if t.freeHead != 0 {
		id = t.freeHead
		t.freeHead = t.slots[id].mark
	} else {
		if uint(len(t.slots)) > h.recordsFrom {
			h.recordsShort(t)
		}
		id = uint32(len(t.slots))
		t.slots = append(t.slots, recordSlot{})
	}
	s := &t.slots[id]
	s.rec = rec
	s.inUse = true
	s.mark = 0 // an open mark comes to it by who is given its number
	s.touched = true
	t.live++
	h.touchedRecords = append(h.touchedRecords, recordRef{table: table, id: id})
	return id
}

// lastRecord is the last number a table of records gives: what a Value has room
// for beside the table's own (RecordValue).
const lastRecord = 1<<29 - 1

// recordReserve is how many of its numbers a table of records gives only once a
// major collection is asked for, which has the numbers of the dead given again.
const recordReserve = 4096

// recordsShort is told that t gives one of its last numbers. As the space of the
// objects does (spaceSpent), they end the script at a safepoint, where a
// collection frees no more than there are left, and one past the last there is
// none: OnExhausted is told, and no number is given twice.
//
//go:noinline
func (h *Heap) recordsShort(t *recordTableState) {
	if uint(len(t.slots)) > h.recordsFrom+recordReserve {
		h.exhausted = true
		if h.OnExhausted != nil {
			h.OnExhausted()
		}
		panic(ErrMemoryLimit)
	}
	if !h.cage.spent {
		h.cage.spent = true
		h.RequestMajorGC()
		h.setDue()
	}
}

// recordsScarce reports whether a table of records has fewer than twice
// recordReserve numbers left to give, those of the dead among them.
func (h *Heap) recordsScarce() bool {
	for i := range h.records {
		if uint(h.records[i].live)+recordReserve > h.recordsFrom {
			return true
		}
	}
	return false
}

// RecordGrew counts n more bytes of Go's that a record keeps -- its own and
// its tables' -- as allocation, and as memory the heap holds until a major
// collection finds the record dead and its KillRecord says RecordFreed: Go's
// collector cannot free it before, and nothing else tells the heap that a
// script which allocates little of its own makes and drops such records.
func (h *Heap) RecordGrew(n uint64) {
	h.recordBytes += n
	h.externGrew(n)
}

// RecordFreed takes back n bytes RecordGrew counted.
func (h *Heap) RecordFreed(n uint64) { h.recordBytes -= n }

// RecordKept counts n more bytes of Go's that a record keeps besides, and
// RecordLet that it keeps n fewer: a function's syntax tree, a layout's index.
// They count in when a major collection is due (onGo), and in no other size of the
// heap's (inUse).
func (h *Heap) RecordKept(n uint64) { h.recordSide += n }

// RecordLet is RecordKept's undoing.
func (h *Heap) RecordLet(n uint64) { h.recordSide -= n }

// TouchRecord places an existing record on the touched list (at most once per
// GC cycle). Must be called with no safepoint between the touch and the write
// (TestHeapTouchAndWrite).
func (h *Heap) TouchRecord(table RecordTable, id uint32) {
	if id == 0 {
		return
	}
	t := &h.records[table]
	if int(id) >= len(t.slots) {
		return
	}
	s := &t.slots[id]
	if !s.inUse || s.touched {
		return
	}
	if h.mistold != nil {
		return // a test's planted fault (MisTell)
	}
	s.touched, s.clean = true, false
	h.touchedRecords = append(h.touchedRecords, recordRef{table: table, id: id})
}

// NamesWeakly is TouchRecord for the write of a name that keeps nothing alive:
// a minor collection need not hear of it, but the last step of an open mark in
// steps has to, which passes by what a look ahead has found clean.
func (h *Heap) NamesWeakly(table RecordTable, id uint32) {
	if h.steps.on {
		h.TouchRecord(table, id)
	}
}

// NamesLayout is NamesWeakly for the name of the layout of that number, which
// is no news to the mark where it has reached the layout.
func (h *Heap) NamesLayout(table RecordTable, id, layout uint32) {
	if h.steps.on && layout != 0 {
		if !h.isRecordReached(RecordShape, layout) {
			h.TouchRecord(table, id)
		} else if h.noted != nil {
			h.noted.add(nameOf(table, id), nameOf(RecordShape, layout))
		}
	}
}

// GetRecord returns the live Record at (table, id), or nil if absent/dead.
func (h *Heap) GetRecord(table RecordTable, id uint32) Record {
	if id == 0 {
		return nil
	}
	t := &h.records[table]
	if int(id) >= len(t.slots) {
		return nil
	}
	s := &t.slots[id]
	if !s.inUse {
		return nil
	}
	return s.rec
}

// RecordCount returns the number of currently live records in table.
func (h *Heap) RecordCount(table RecordTable) int {
	return h.records[table].live
}

// IsRecordLive reports whether (table, id) is alive under the current
// collection state (for major GC: marked in the current cycle; otherwise: inUse).
func (h *Heap) IsRecordLive(table RecordTable, id uint32) bool {
	if id == 0 {
		return false
	}
	t := &h.records[table]
	if int(id) >= len(t.slots) {
		return false
	}
	s := &t.slots[id]
	if !s.inUse {
		return false
	}
	if h.recordMajorActive {
		return s.mark == h.recordMarkGen
	}
	return true
}

func (h *Heap) visitRecord(table RecordTable, id uint32, v *Visitor) {
	if id == 0 || int(table) >= numRecordTables {
		return
	}
	if h.OnVisitRecord != nil {
		h.OnVisitRecord(table, id)
	}
	if v.remembered != nil {
		v.remembered.name(uint64(table)<<32 | uint64(id))
	}
	t := &h.records[table]
	if int(id) >= len(t.slots) {
		return
	}
	s := &t.slots[id]
	if !s.inUse {
		return
	}
	if v.onRecord != nil {
		v.onRecord(table, id)
		return
	}
	if v.onVisitRef != nil {
		// Verifier mode: record tracing is handled via verifyRecordMark if active.
		if h.verifyRecordSeen != nil {
			key := recordRef{table: table, id: id}
			if !h.verifyRecordSeen[key] {
				h.verifyRecordSeen[key] = true
				h.verifyRecordWork = append(h.verifyRecordWork, key)
			}
		}
		return
	}
	if s.mark == h.recordMarkGen {
		return
	}
	if !v.isMajor {
		if v.notes {
			s.mark = h.recordMarkGen
			h.steps.records = append(h.steps.records, recordRef{table: table, id: id})
		}
		return
	}
	s.mark = h.recordMarkGen
	h.recordWorklist = append(h.recordWorklist, recordRef{table: table, id: id})
}

func (h *Heap) drainRecordWorklist(v *Visitor) {
	for len(h.recordWorklist) > 0 {
		n := len(h.recordWorklist) - 1
		rr := h.recordWorklist[n]
		h.recordWorklist = h.recordWorklist[:n]
		s := &h.records[rr.table].slots[rr.id]
		if s.inUse && s.rec != nil {
			s.rec.TraceRecord(v)
		}
	}
}

func (h *Heap) traceTouchedRecordsMinor(v *Visitor) {
	for _, rr := range h.touchedRecords {
		s := &h.records[rr.table].slots[rr.id]
		if s.inUse && s.rec != nil {
			s.rec.TraceRecord(v)
		}
	}
}

func (h *Heap) sweepTouchedRecordsMinor() {
	isLive := h.isLiveMinor
	alwaysLive := func(table RecordTable, id uint32) bool {
		if id == 0 || int(table) >= numRecordTables {
			return false
		}
		t := &h.records[table]
		return int(id) < len(t.slots) && t.slots[id].inUse
	}
	for _, rr := range h.touchedRecords {
		s := &h.records[rr.table].slots[rr.id]
		if s.inUse && s.rec != nil {
			s.rec.SweepRecordWeak(false, isLive, alwaysLive)
		}
		s.touched = false
	}
	h.touchedRecords = h.touchedRecords[:0]
}

// isRecordReached reports whether the mark of a major collection has reached a
// record.
func (h *Heap) isRecordReached(table RecordTable, id uint32) bool {
	if id == 0 || int(table) >= numRecordTables {
		return false
	}
	t := &h.records[table]
	return int(id) < len(t.slots) && t.slots[id].inUse && t.slots[id].mark == h.recordMarkGen
}

// IsReached reports, for the runtime's part of a look ahead (LookPart), whether the
// mark has reached ref.
func (h *Heap) IsReached(ref Ref) bool { return h.isLiveMajor(ref) }

// IsRecordReached is isRecordReached for the runtime's part of a look ahead and of
// the end of a mark (LookPart, TraceLast).
func (h *Heap) IsRecordReached(table RecordTable, id uint32) bool {
	return h.isRecordReached(table, id)
}

// recordLook asks a record, by the sweep that is to come, whether it names
// anything that is dead, or not reached yet: isLive and isRecordLive say that
// all is alive, so that the sweep lets go of nothing, and dead that one was not.
type recordLook struct {
	h    *Heap
	dead bool

	// What is dead of it, the first: an object, or, where ref is 0, a record.
	ref Ref
	rec recordRef

	object func(Ref) bool // isLive and isRecordLive, made once for all records
	record func(RecordTable, uint32) bool

	// names are what the record named, noted where notes says so.
	notes bool
	names []weakName
}

// weakName is an object, by its reference, or a record (nameOf), in a word: a struct of
// the two would have the compiler make an equality function.
type weakName uint64

func nameOf(table RecordTable, id uint32) weakName {
	return 1<<63 | weakName(table)<<32 | weakName(id)
}

// parts are the object or the record that n is.
func (n weakName) parts() (Ref, recordRef) {
	if n>>63 == 0 {
		return Ref(n), recordRef{}
	}
	return RefNull, recordRef{table: RecordTable(n >> 32 & 0xff), id: uint32(n)}
}

// notedNames is what a look ahead found, for checkNames.
type notedNames struct {
	// of is what each record found clean named then, and what it was given since
	// that need not be told of (NamesLayout).
	of map[weakName][]weakName
	// reached are the layouts that the mark had reached by the look's last part, by
	// number.
	reached []bool
}

func (m *notedNames) add(rec, n weakName) {
	if l, ok := m.of[rec]; ok {
		m.of[rec] = append(l, n)
	}
}

// known reports whether n is a layout that the mark had reached by the look.
func (m *notedNames) known(n weakName) bool {
	_, rec := n.parts()
	return rec.id != 0 && rec.table == RecordShape && int(rec.id) < len(m.reached) && m.reached[rec.id]
}

func (h *Heap) newLook() *recordLook {
	l := &recordLook{h: h}
	l.object, l.record = l.isLive, l.isRecordLive
	return l
}

func (l *recordLook) isLive(ref Ref) bool {
	if l.notes && ref != RefNull {
		l.names = append(l.names, weakName(ref))
	}
	if !l.dead && !l.h.isLiveMajor(ref) {
		// Neither names the record of an earlier question (Ask's helper).
		l.dead, l.ref, l.rec = true, ref, recordRef{}
	}
	return true
}

func (l *recordLook) isRecordLive(table RecordTable, id uint32) bool {
	if l.notes && id != 0 {
		l.names = append(l.names, nameOf(table, id))
	}
	if !l.dead && !l.h.isRecordReached(table, id) {
		l.dead, l.ref, l.rec = true, RefNull, recordRef{table: table, id: id}
	}
	return true
}

// what names what is dead.
func (l *recordLook) what() string {
	if l.ref != RefNull {
		return "the object " + l.h.nameObject(l.ref)
	}
	if l.rec.id == 0 {
		return GoneBefore
	}
	return fmt.Sprintf("the record %d of table %d", l.rec.id, l.rec.table)
}

// GoneBefore is what Ask says of a name that had nothing left to name: of what an
// earlier collection found dead, or Go's.
const GoneBefore = "what was gone before"

// at reports whether the record in s names nothing that is dead.
func (l *recordLook) at(s *recordSlot) bool {
	l.dead, l.names = false, l.names[:0]
	l.h.looking = true
	s.rec.SweepRecordWeak(true, l.object, l.record)
	l.h.looking = false
	return !l.dead
}

// Noted reports whether a look ahead noted what each record named, for a check that is
// to come (NamesTold).
func (h *Heap) Noted() bool { return h.noted != nil }

// noteNames keeps, in a heap that poisons, what the record of that number, just
// looked at and found clean, names weakly (checkNames).
func (l *recordLook) noteNames(rec weakName) {
	if l.h.noted == nil {
		l.h.noted = &notedNames{of: map[weakName][]weakName{}}
	}
	l.h.noted.of[rec] = append(l.h.noted.of[rec][:0], l.names...)
}

// noteReached keeps which layouts the mark has reached, as a part of the look is done
// with its records: a mark that is ended at once has no part after it. A site of a
// template found clean may note the layout that arrays start with later, with no word:
// it is among those. A part begins with nothing on the mark's lists, so that all that the
// template leads to had been reached: its realm, the Array.prototype of that, and the
// layout with it.
func (l *recordLook) noteReached() {
	if m := l.h.noted; m != nil {
		m.reached = m.reached[:0]
		for i := range l.h.records[RecordShape].slots {
			m.reached = append(m.reached, l.h.isRecordReached(RecordShape, uint32(i)))
		}
	}
}

// checkNames panics where the record in s, just looked at (at), which the last step
// passes by, names something that it did not when the look ahead was at it, and that
// nobody told of (NamesTold), whether that has died or not. That a name was written
// with no word shows by itself only where what it names dies in the same mark; here
// each such write shows that a program makes between the look and the last step. A
// layout that the mark had reached by the look is let pass: it cannot die in the mark.
func (l *recordLook) checkNames(s *recordSlot, rec recordRef) {
	was, ok := l.h.noted.of[nameOf(rec.table, rec.id)]
	if !ok {
		return
	}
	var told []weakName
	asked, sorted := false, false
	for i, n := range l.names {
		// A record of thousands of names has them nearly always as they were, and in
		// their order: it is put in the numbers' order once one is not.
		if !sorted && i < len(was) && was[i] == n {
			continue
		}
		if !sorted {
			slices.Sort(was)
			sorted = true
		}
		if _, ok := slices.BinarySearch(was, n); ok || l.h.noted.known(n) {
			continue
		}
		if !asked && l.h.NamesTold != nil {
			asked = true
			l.h.NamesTold(s.rec, func(ref Ref) bool {
				told = append(told, weakName(ref))
				return true
			}, func(table RecordTable, id uint32) bool {
				told = append(told, nameOf(table, id))
				return true
			})
			slices.Sort(told)
		}
		if _, ok := slices.BinarySearch(told, n); ok {
			continue
		}
		l.ref, l.rec = n.parts()
		where, what := "", ""
		if l.h.NamedWhere != nil {
			where = l.h.NamedWhere(s.rec, func(ref Ref) bool { return weakName(ref) == n }, func(table RecordTable, id uint32) bool { return id != 0 && nameOf(table, id) == n })
		}
		if named, ok := l.h.GetRecord(l.rec.table, l.rec.id).(fmt.Stringer); ok && l.ref == RefNull {
			what = " (" + named.String() + ")"
		}
		panic(fmt.Sprintf("heap: the record %d of table %d (%T) names %s%s, which it did not when a look ahead was at it, and nobody told of%s", rec.id, rec.table, s.rec, l.what(), what, where))
	}
}

// Looking reports whether the sweep of a record under way is a look ahead, which
// is to write nothing (Record's SweepRecordWeak).
func (h *Heap) Looking() bool { return h.looking }

// Ask runs sweep, a sweep of the runtime's own, as a look ahead does and returns
// what it named that is dead, or not reached yet: "" for nothing.
func (h *Heap) Ask(sweep func(isLive func(Ref) bool, isRecordLive func(RecordTable, uint32) bool)) string {
	// A look at the JIT's state asks of thousands of things, one after another.
	l := h.spans.look.asks
	if l == nil {
		l = h.newLook()
		h.spans.look.asks = l
	}
	l.dead = false
	was := h.looking
	h.looking = true
	sweep(l.object, l.record)
	h.looking = was
	if !l.dead {
		return ""
	}
	return l.what()
}

// MarksAgain reports whether a mark is under way that only compares a mark in
// steps with one at a stroke (checkSteps).
func (h *Heap) MarksAgain() bool { return h.steps.known != nil }

// LookAt asks the record as a look ahead does and reports whether it is clean,
// for a test of what that writes: nothing. ok is false where there is none.
func (h *Heap) LookAt(table RecordTable, id uint32) (clean, ok bool) {
	t := &h.records[table]
	if int(id) >= len(t.slots) || !t.slots[id].inUse || t.slots[id].rec == nil {
		return false, false
	}
	return h.newLook().at(&t.slots[id]), true
}

// WillPassBy reports, for a test, whether the look ahead of the open mark is
// done and the last step is to pass by the record.
func (h *Heap) WillPassBy(table RecordTable, id uint32) bool {
	t := &h.records[table]
	return h.steps.on && h.steps.ahead && int(id) < len(t.slots) && t.slots[id].clean
}

// MarkOpen reports whether a mark in steps is open: what the caches of the
// runtime take is to be listed for its last step.
func (h *Heap) MarkOpen() bool { return h.steps.on }

// Counted is a Record of which something is counted anew at each major
// collection, once for each that lives: at a look ahead, or before its sweep.
type Counted interface{ CountRecord() }

func (s *recordSlot) count() {
	if c, ok := s.rec.(Counted); ok {
		c.CountRecord()
	}
}

// lookedTables are the tables whose records a look ahead goes through: the
// others have few.
var lookedTables = [...]RecordTable{RecordShape, RecordTemplate}

// lookRecords is how many records a look ahead goes through between two looks
// at the clock.
const lookRecords = 32

// lookAhead does what it can of the last step's sweep before it, a part for
// about as long as it is given, or, in a test, for as many records as a step
// scans objects, and reports whether there is no more. The mark's list is empty
// then, the roots have been read again, and nearly all that will be reached has
// been. First it visits what the runtime keeps besides (LookAhead), which may
// put something on the list again. Then it asks each record that is reached
// whether it names anything that is not. One that does not is clean: marks only
// grow, so that it stays so until something is written into it, of which the
// record's barrier tells, or, of what a mark need not follow, NamesWeakly or a
// list of the runtime's (SweepFilled). The last step passes by the clean ones, and
// sweeps the others: what is not reached at the look may be yet, and is let go of by
// nobody before the mark is at its end.
func (h *Heap) lookAhead(most time.Duration) bool {
	m := &h.steps
	start := h.stepNow()
	h.busy = true
	h.beginStep()
	v := &Visitor{h: h, isMajor: true, stepping: true}
	if h.LookAhead != nil && m.lookTable+m.lookAt == 0 {
		h.LookAhead(v, func() { h.drainWorklist(v) })
		h.endWait()
		h.stepLoose(v)
	}
	done := false
	if len(h.worklist)+len(h.recordWorklist)+len(m.large) == 0 {
		done = h.lookRecords(start, most) && h.lookExterns(start, most) && (h.LookPart == nil || h.lookParts(v, start, most))
	}
	h.endStep(v)
	h.busy = false
	return done
}

func (h *Heap) lookRecords(start, most time.Duration) bool {
	m := &h.steps
	l := h.newLook()
	l.notes = h.cfg.Poison
	defer l.noteReached()
	test := h.cfg.Steps.Objects
	for n := 1; m.lookTable < len(lookedTables); {
		t := &h.records[lookedTables[m.lookTable]]
		if m.lookAt++; m.lookAt >= len(t.slots) {
			m.lookTable, m.lookAt = m.lookTable+1, 0
			continue
		}
		s := &t.slots[m.lookAt]
		if !s.inUse || s.rec == nil || s.mark != h.recordMarkGen || s.touched {
			continue
		}
		if s.clean = l.at(s); s.clean && l.notes {
			l.noteNames(nameOf(lookedTables[m.lookTable], uint32(m.lookAt)))
		}
		m.stats.Looked++
		if !s.looked {
			s.looked = true
			s.count()
		}
		if n++; test != 0 && n > test || test == 0 && n%lookRecords == 0 && h.stepNow()-start >= most {
			return false
		}
	}
	return true
}

// lookExterns lists the owners of payloads that the mark has not reached: the last
// step asks no other whether a word of the stack points into its payload, nor
// whether it is alive. Those that come to be old meanwhile are at the list's end.
func (h *Heap) lookExterns(start, most time.Duration) bool {
	m := &h.steps
	test := h.cfg.Steps.Objects
	for n := 1; m.lookExtern < len(h.oldExterns); n++ {
		if !h.isLiveMajor(h.oldExterns[m.lookExtern]) {
			m.externs = append(m.externs, int32(m.lookExtern))
		}
		m.lookExtern++
		if test != 0 && n > test || test == 0 && n%(8*lookRecords) == 0 && h.stepNow()-start >= most {
			return false
		}
	}
	return true
}

// sweepExterns lets go of the payloads of the owners a major collection found dead.
func (h *Heap) sweepExterns() {
	m, old := &h.steps, h.oldExterns
	live, from := old[:0], 0
	for _, i := range m.externs {
		if ref := old[i]; !h.isLiveMajor(ref) {
			live = append(live, old[from:i]...) // at most back to where they are
			from = int(i) + 1
			h.dropExtern(ref)
		}
	}
	live = append(live, old[from:m.lookExtern]...)
	if h.lists() {
		for _, ref := range live {
			if !h.isLiveMajor(ref) {
				panic("heap: a look ahead has listed no " + h.nameObject(ref) + ", whose payload dies")
			}
		}
	}
	for _, ref := range old[m.lookExtern:] {
		if h.isLiveMajor(ref) {
			live = append(live, ref)
		} else {
			h.dropExtern(ref)
		}
	}
	for _, e := range h.youngExterns {
		if ref := e.owner; h.isLiveMajor(ref) {
			live = append(live, ref)
		} else {
			h.dropExtern(ref)
		}
	}
	h.oldExterns = live
	h.youngExterns, h.replacedExterns = h.youngExterns[:0], h.replacedExterns[:0]
	m.lookExtern, m.externs = 0, m.externs[:0]
}

func (h *Heap) lookParts(v *Visitor, start, most time.Duration) bool {
	m := &h.steps
	test := h.cfg.Steps.Objects
	for n := 1; ; n++ {
		first := !m.lookPart
		if m.lookPart = true; !h.LookPart(v, first) {
			return true
		}
		// The first are whole tables, each of them long.
		if test != 0 && n > test || test == 0 && (first || n%lookRecords == 0 || n < 4) && h.stepNow()-start >= most {
			return false
		}
	}
}

func (h *Heap) sweepRecordsMajor() {
	isLive := h.isLiveMajor
	isRecLive := h.isRecordReached
	if h.SweepFilled != nil {
		h.SweepFilled(isLive, isRecLive)
	}
	look := h.newLook()
	checked := h.lists()
	look.notes = h.noted != nil
	// First sweep weak entries on all surviving records.
	dead := h.deadRecords[:0]
	for tbl := RecordTable(0); tbl < numRecordTables; tbl++ {
		t := &h.records[tbl]
		for i := 1; i < len(t.slots); i++ {
			s := &t.slots[i]
			if !s.inUse {
				continue
			}
			clean, looked := s.clean, s.looked
			s.touched, s.clean, s.looked = false, false, false
			if s.mark != h.recordMarkGen {
				dead = append(dead, recordRef{table: tbl, id: uint32(i)})
				continue
			}
			if s.rec == nil || tbl == RecordCode {
				continue // code names nothing by itself: its template does
			}
			if !looked {
				s.count()
			}
			if !clean {
				s.rec.SweepRecordWeak(true, isLive, isRecLive)
				h.steps.stats.Swept++
			} else if h.steps.stats.Passed++; checked {
				if !look.at(s) {
					panic(fmt.Sprintf("heap: the record %d of table %d (%T) names what has died, %s, which was written into it with no word to anyone since a look ahead", i, tbl, s.rec, look.what()))
				}
				if look.notes {
					look.checkNames(s, recordRef{table: tbl, id: uint32(i)})
				}
			}
		}
	}
	if h.noted != nil && h.NamesTold != nil {
		h.NamesTold(nil, nil, nil)
	}
	h.noted = nil
	// Then kill and free all unreachable records.
	for _, rr := range dead {
		t := &h.records[rr.table]
		s := &t.slots[rr.id]
		if s.rec != nil {
			s.rec.KillRecord()
		}
		s.rec = nil
		s.inUse = false
		s.mark = t.freeHead
		t.freeHead = rr.id
		t.live--
	}
	if h.deadRecords = dead[:0]; cap(dead) > 1<<13 {
		h.deadRecords = nil
	}
	h.touchedRecords = h.touchedRecords[:0]
}

// --- Shared ValueArray stores (docs/engine-heap-design.md, "Element stores") ---

// MarkStoreShared marks a ValueArray as shared (copy-on-write) and records its
// immutable literalSiteID in Header.Aux32 (never a Go pointer before slots).
func (h *Heap) MarkStoreShared(store Ref, literalSiteID uint32) {
	va := h.ValueArrayHeader(store)
	va.Flags |= FlagShared
	va.Aux32 = literalSiteID
}

// StoreLiteralSiteID returns the literal site ID recorded on a shared ValueArray.
func (h *Heap) StoreLiteralSiteID(store Ref) uint32 {
	return h.ValueArrayHeader(store).Aux32
}

// OwnArrayElems ensures arr owns a private (non-shared) ValueArray store.
// If arr's current store is FlagShared, it allocates a private copy of the
// required length while keeping arr and the old shared store rooted, copies
// elements, publishes the new store through the object barrier, and clears
// ObjFlagSharedElems. If allocation fails (e.g. ErrMemoryLimit), arr keeps the
// shared store untouched (TestHeapSharedStoreDetachOnTruncate).
func (h *Heap) OwnArrayElems(arr Ref, targetLen uint32, truncate bool) (Ref, error) {
	ah := h.ArrayHeader(arr)
	if ah.Elems == RefNull {
		return RefNull, nil
	}
	oldStore := h.cage.refOf(h.cage.addrOf(ah.Elems) - ValueArrayHdrSize)
	oldVA := h.ValueArrayHeader(oldStore)
	if !oldVA.IsShared() {
		return oldStore, nil
	}

	copyLen := oldVA.InitLen
	if truncate && targetLen < copyLen {
		copyLen = targetLen
	}
	allocCap := copyLen
	if targetLen > allocCap {
		allocCap = targetLen
	}

	newStore, err := h.AllocValueArray(KindValueArray, allocCap)
	if err != nil {
		// Allocation failed: arr keeps the shared store untouched.
		return RefNull, err
	}

	if copyLen > 0 {
		srcBase := unsafe.Add(h.cage.ptrAt(oldStore), ValueArrayHdrSize)
		dstBase := unsafe.Add(h.cage.ptrAt(newStore), ValueArrayHdrSize)
		copy(
			unsafe.Slice((*Value)(dstBase), copyLen),
			unsafe.Slice((*Value)(srcBase), copyLen),
		)
	}
	newVA := h.ValueArrayHeader(newStore)
	newVA.InitLen = copyLen

	// Publish through the object barrier on arr and clear ObjFlagSharedElems.
	ah = h.ArrayHeader(arr)
	ah.Elems = h.cage.refOf(h.cage.addrOf(newStore) + ValueArrayHdrSize)
	ah.Length = copyLen
	ah.Aux16 &^= ObjFlagSharedElems
	h.ObjectBarrier(arr)
	return newStore, nil
}
