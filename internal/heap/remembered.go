package heap

import (
	"cmp"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unsafe"
)

// What a minor collection goes by is that each old object, and each record it
// does not look at anyway, that was given a young reference has told the
// barrier. VerifyMinor finds one that did not only where nothing else leads to
// the young object: most stores are of a value a register, the goroutine's
// stack or a frame still has at the next safepoint, which promotes it, and the
// lost edge does no harm until a program is unlucky. Unremembered looks at the
// edges themselves, whatever else has the value.
//
// Before a minor collection it walks every old object, with its Go payload and
// the slots of its table, every record that is not touched and every traced
// reference that is not new, dead ones too, and says which name a young object
// and are in no list the collection reads, or whose card is clean.
//
// It passes over:
//   - what is young: the collection scans all of it that it finds alive;
//   - what the runtime has every minor collection visit, whole, because Go code
//     or native code writes to it as it runs (OnVisitedWhole), and what it
//     lists otherwise (Remembering);
//   - the numbers of layouts and other records, and the names, that something
//     old has: a minor collection frees none, so that it finds nothing by them.
//     These have a check of their own, of what was written since the last
//     collection (namedAt);
//   - weak edges, which TracePayload and TraceRecord do not visit: the caches
//     and the JIT's lists have checks of their own (OnBeforeMinor). An
//     ephemeron table's are walked, since the collection reads its cards;
//   - the process's immortal objects, whose pages are read only.
//
// It looks as well at what the next minor collection passes over in what it does
// read, the roots, the payloads and the records that it was told of, because the
// last one visited it (PassesSeen).
type remembered struct {
	h *Heap
	v Visitor
	// logged is what remSet has: an object's flag says that it is there, not
	// that it is.
	logged  map[Ref]bool
	touched map[recordRef]bool
	// Visited whole.
	records  map[recordRef]bool
	payloads map[unsafe.Pointer]bool

	// owner, or rec, is what is walked, and bad the first reference of it that
	// was found.
	owner Ref
	rec   recordRef
	bad   Ref
	// in is where in the owner bad was, where the walk knows.
	in    string
	found []string

	// noted says that names is to be given what the walk visits of records and
	// atoms (name), and of the layout of an object.
	noted bool
	names []uint64
	atom  func(*Visitor, uint32) // what namesOf has the heap do with an atom, made once
}

// namedAt is what the old objects and the records named when the last
// collection ended: layouts and other records, by their numbers, and atoms. A
// mark that is made in steps finds these by who names them alone, and may have
// been at an owner that is given another; what gives it one so tells the
// barrier, as it does of a reference, whether the value beside it is one or
// not. No minor collection frees any, so that no program fails for it: the look
// before one compares. An owner that names fewer needs no barrier, what is
// given one that dies in the sweep loses it there, and an atom that is never
// freed (KeepsAtom) is no matter.
//
// It is two lists, in which each owner has its names together: a list of its
// own for each owner was an object of Go's for each, thousands a collection,
// which a test of what a script allocates counted as the script's.
type namedAt struct {
	owners []namer  // the objects, by their references, and then the records, by theirs
	names  []uint64 // those of each owner in order
}

// namer is an old object, ref, or where that is 0 the record rec, whose names
// are namedAt's from from to to.
type namer struct {
	_        [0]func()
	ref      Ref
	rec      recordRef
	from, to int
}

func (n *namer) compare(m namer) int {
	if (n.ref == RefNull) != (m.ref == RefNull) {
		return cmp.Compare(m.ref, n.ref) // records last
	}
	return cmp.Or(cmp.Compare(n.ref, m.ref), cmp.Compare(n.rec.table, m.rec.table), cmp.Compare(n.rec.id, m.rec.id))
}

func (n *namedAt) add(ref Ref, rr recordRef, names []uint64) {
	from := len(n.names)
	n.names = append(n.names, names...)
	n.owners = append(n.owners, namer{ref: ref, rec: rr, from: from, to: len(n.names)})
}

// of is what the object ref, or where that is 0 the record rr, named, and
// whether it is one of n's.
func (n *namedAt) of(ref Ref, rr recordRef) ([]uint64, bool) {
	i, ok := slices.BinarySearchFunc(n.owners, namer{ref: ref, rec: rr}, func(a, b namer) int { return a.compare(b) })
	if !ok {
		return nil, false
	}
	return n.names[n.owners[i].from:n.owners[i].to], true
}

// bytes is what of Go's heap n takes (OfGos).
func (n *namedAt) bytes() uint64 {
	if n == nil {
		return 0
	}
	return uint64(cap(n.owners))*uint64(unsafe.Sizeof(namer{})) + uint64(cap(n.names))*8
}

// atomName is what name is given for the atom id: no table has the number.
func atomName(id uint32) uint64 { return 1<<63 | uint64(id) }

func (c *remembered) name(n uint64) {
	if c.noted {
		c.names = append(c.names, n)
	}
}

// namesOf are the names of the object ref, or of the record rr where ref is 0.
func (c *remembered) namesOf(ref Ref, rr recordRef) []uint64 {
	h := c.h
	c.owner, c.rec, c.names, c.noted = ref, rr, c.names[:0], true
	atoms := h.OnVisitAtom
	if c.atom == nil {
		c.atom = func(_ *Visitor, id uint32) {
			if h.KeepsAtom == nil || !h.KeepsAtom(id) {
				c.name(atomName(id))
			}
		}
	}
	h.OnVisitAtom = c.atom
	if ref == RefNull {
		h.records[rr.table].slots[rr.id].rec.TraceRecord(&c.v)
	} else {
		hdr := h.Header(ref)
		if hasLayout(hdr.Kind) {
			c.name(uint64(RecordShape)<<32 | uint64(hdr.Aux32))
		}
		if p := c.payload(); p != nil {
			p.TracePayload(&c.v)
		}
	}
	h.OnVisitAtom = atoms
	c.noted, c.bad, c.in = false, RefNull, ""
	slices.Sort(c.names)
	c.names = slices.Compact(c.names)
	return c.names
}

// hasLayout reports whether the header of an object of kind k has the number of
// a layout: the kinds of what a script has as an object come first.
func hasLayout(k Kind) bool { return k < KindValueArray }

// noteNames has the look before the next minor collection know what is named
// now, as a collection has ended, where that one is to look.
func (h *Heap) noteNames() {
	h.named = nil
	if h.cfg.Remembered == 0 || !h.spans.whole || (h.minorsAsked+1)%h.cfg.Remembered != 0 {
		return
	}
	n := &namedAt{}
	c := &remembered{h: h}
	c.v = Visitor{h: h, onVisitRef: c.visit, remembered: c}
	h.settleSpans()
	h.eachListed(func(ref Ref) {
		if h.Header(ref).Color() != ColorYoung {
			n.add(ref, recordRef{}, c.namesOf(ref, recordRef{}))
		}
	})
	slices.SortFunc(n.owners, func(a, b namer) int { return a.compare(b) })
	for table := range h.records {
		for id := 1; id < len(h.records[table].slots); id++ {
			if s := &h.records[table].slots[id]; s.inUse && s.rec != nil {
				rr := recordRef{RecordTable(table), uint32(id)}
				n.add(RefNull, rr, c.namesOf(RefNull, rr))
			}
		}
	}
	h.named = n
}

// eachListed calls f with each object the heap has listed.
func (h *Heap) eachListed(f func(Ref)) {
	for _, o := range h.spans.objs {
		f(o.ref)
	}
	for _, l := range [2][]*losEntry{h.oldLOS, h.youngLOS} {
		for _, e := range l {
			f(e.ref)
		}
	}
}

// given looks for what the owner, the object ref or the record rr, which no
// list has, names and did not when the last collection ended.
func (c *remembered) given(ref Ref, rr recordRef) {
	if c.h.named == nil {
		return
	}
	had, ok := c.h.named.of(ref, rr)
	if !ok {
		return // made old since, or the record since
	}
	for _, n := range c.namesOf(ref, rr) {
		if _, ok := slices.BinarySearch(had, n); ok {
			continue
		}
		what := fmt.Sprintf("record %d of table %d", uint32(n), n>>32)
		if n>>63 != 0 {
			what = fmt.Sprintf("atom %d", uint32(n))
		}
		c.fail("names " + what + " since the last collection, and no barrier told of it")
		return
	}
}

// lost is what the looks before minor collections found, in all heaps of the
// process. The panic of a finding may be recovered, by the runtime or by a
// test, and its words end up in the middle of a test's message.
var lost lostEdges

type lostEdges struct {
	mu    sync.Mutex
	n     int
	first string
}

func (l *lostEdges) note(found []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n == 0 {
		l.first = found[0]
	}
	l.n += len(found)
}

// Lost returns how many stores the looks found that no barrier told of, and
// the first (Checks' Remembered).
func Lost() (n int, first string) {
	lost.mu.Lock()
	defer lost.mu.Unlock()
	return lost.n, lost.first
}

// Remembering reports whether v asks for what the next minor collection has to
// be told of (Checks' Remembered): it is given what such a collection would
// visit, but for what the runtime lists elsewhere than at the owner.
func (v *Visitor) Remembering() bool { return v.remembered != nil }

// PassesCaches reports whether v asks for what a record has that its barrier
// tells of, and not for what a cache of its took, of which the runtime has lists
// of its own (TraceFilled): the check above does, and that after a step.
func (v *Visitor) PassesCaches() bool { return v.remembered != nil || v.told }

// rememberedDue reports whether the minor collection about to run is one to
// check, one of each cfg.Remembered.
func (h *Heap) rememberedDue() bool {
	if h.cfg.Remembered == 0 || !h.spans.whole {
		return false
	}
	h.minorsAsked++
	return h.minorsAsked%h.cfg.Remembered == 0
}

// Unremembered names the old objects, the records and the traced references
// that hold a young object with the next minor collection not told of it: none,
// but for a fault. h has listed its objects since it was made (Checks'
// Remembered, Poison or Stress), or it panics.
func (h *Heap) Unremembered() []string {
	if !h.spans.whole {
		panic("heap: what is remembered is asked of a heap that does not list its objects")
	}
	h.reconcileConsumed()
	c := &remembered{
		h:        h,
		logged:   make(map[Ref]bool, len(h.remSet)),
		touched:  make(map[recordRef]bool, len(h.touchedRecords)),
		records:  map[recordRef]bool{},
		payloads: map[unsafe.Pointer]bool{},
	}
	c.v = Visitor{h: h, onVisitRef: c.visit, remembered: c}
	for _, ref := range h.remSet {
		c.logged[ref] = true
	}
	for _, rr := range h.touchedRecords {
		c.touched[rr] = true
	}
	if h.OnVisitedWhole != nil {
		h.OnVisitedWhole(
			func(table RecordTable, id uint32) { c.records[recordRef{table, id}] = true },
			func(p Payload) { c.payloads[dataOf(p)] = true })
	}

	h.settleSpans()
	h.eachListed(c.object)
	c.owner = RefNull
	for table := range h.records {
		for id := 1; id < len(h.records[table].slots); id++ {
			s := &h.records[table].slots[id]
			c.rec = recordRef{RecordTable(table), uint32(id)}
			if !s.inUse || s.rec == nil || c.records[c.rec] {
				continue
			}
			if c.touched[c.rec] {
				c.passedOver(s.rec.TraceRecord)
				c.report()
				continue
			}
			s.rec.TraceRecord(&c.v)
			c.report()
			c.given(RefNull, c.rec)
		}
	}
	c.rec = recordRef{}
	for i := range h.tracedRefs.slots {
		if s := &h.tracedRefs.slots[i]; s.inUse && !s.isNew {
			c.v.VisitValue(s.val)
			if c.bad != RefNull {
				c.in = fmt.Sprintf("the traced reference %d", i)
				c.report()
			}
		}
	}
	if h.TraceRoots != nil {
		c.passedOver(h.TraceRoots)
		c.report()
	}
	c.passedOver(func(v *Visitor) { h.prepareAndTraceHandles(v, false) })
	c.report()
	return c.found
}

// MinorVisits is how many references and records the next minor collection is
// given by the roots and by the payloads and records it was told of, but for what
// these lead to, for a test of how that grows.
func (h *Heap) MinorVisits() (n int) {
	v := h.counting(false, &n)
	h.traceNewTracedRefsMinor(v)
	for _, ref := range h.remSet {
		if p := (&remembered{h: h, owner: ref}).payload(); p != nil {
			p.TracePayload(v)
		}
	}
	h.traceTouchedRecordsMinor(v)
	return n
}

// MajorVisits is how many a major collection is given by the roots.
func (h *Heap) MajorVisits() (n int) {
	h.counting(true, &n)
	return n
}

// counting is a visitor that counts in n, which was given the roots.
func (h *Heap) counting(major bool, n *int) *Visitor {
	v := &Visitor{h: h, isMajor: major, asMajor: major, counts: true, onVisitRef: func(Ref) { *n++ }, onRecord: func(RecordTable, uint32) { *n++ }}
	for _, st := range h.stacks {
		st.prepareAndTrace(v, false)
	}
	h.prepareAndTraceHandles(v, false)
	h.traceHostRoots(v)
	h.TraceRoots(v)
	return v
}

// object looks at the object ref, unless it is young.
func (c *remembered) object(ref Ref) {
	h, hdr := c.h, c.h.Header(ref)
	if hasLayout(hdr.Kind) {
		h.checkInlineFlag(ref)
	}
	if hdr.Color() == ColorYoung {
		return
	}
	c.owner = ref
	if hdr.IsLogged() && !c.logged[ref] {
		c.fail("says it is remembered, and no list has it: the next store into it is lost")
		return
	}
	switch hdr.Kind {
	case KindPropStore:
		// Its owner's: the barrier of either will do.
		return
	case KindValueArray, KindEphemeronTable:
		c.slots(ref)
	default:
		if c.logged[ref] {
			if p := c.payload(); p != nil {
				c.passedOver(p.TracePayload)
				c.report()
			}
			return
		}
		h.scan(ref, &c.v)
		c.report()
		if p := c.payload(); p == nil || !c.payloads[dataOf(p)] {
			c.given(ref, recordRef{})
		}
		return
	}
	c.report()
}

// passedOver looks for a young reference that trace gives a visitor and does not
// give a minor collection's, or not as often: it may be in another place too, which
// may be gone at the next one.
func (c *remembered) passedOver(trace func(*Visitor)) {
	given := map[Ref]int{}
	trace(&Visitor{h: c.h, passes: true, onVisitRef: func(ref Ref) { given[ref]++ }})
	trace(&Visitor{h: c.h, onVisitRef: func(ref Ref) {
		if given[ref]--; given[ref] < 0 {
			c.visit(ref)
		}
	}})
	if c.bad == RefNull {
		return
	}
	if c.in = "what the next minor collection passes over"; c.owner != RefNull {
		c.in += " of " + c.payloadField()
	} else {
		c.in += ", " + c.passedAt(trace)
	}
}

// passedAt says where trace gives a visitor bad and does not give it a minor
// collection's: the line that visits it. Where there is none, the two are given the
// same now and were not before, as trace wrote what it had walked already.
func (c *remembered) passedAt(trace func(*Visitor)) string {
	places := func(passes bool) (at []string) {
		trace(&Visitor{h: c.h, passes: passes, onVisitRef: func(ref Ref) {
			if ref == c.bad {
				at = append(at, visitedFrom())
			}
		}})
		return at
	}
	given := map[string]int{}
	for _, at := range places(true) {
		given[at]++
	}
	for _, at := range places(false) {
		if given[at]--; given[at] < 0 {
			return "visited by " + at
		}
	}
	return "which the walk of it wrote after it had passed"
}

// visitedFrom is who called the visitor that calls it, by the function and its line.
func visitedFrom() string {
	var pcs [16]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs[:])])
	for {
		f, more := frames.Next()
		if name := f.Function[strings.LastIndexByte(f.Function, '/')+1:]; !strings.HasPrefix(name, "heap.(*Visitor).") || !more {
			return fmt.Sprintf("%s (%s:%d)", name, f.File[strings.LastIndexByte(f.File, '/')+1:], f.Line)
		}
	}
}

// slots looks at the slots of store no barrier has told of.
func (c *remembered) slots(store Ref) {
	va := c.h.ValueArrayHeader(store)
	var cards []byte
	if c.logged[store] {
		if !va.IsCarded() {
			return
		}
		cards = c.h.cardBytes(store, va.AllocCap)
	}
	base := unsafe.Add(c.h.cage.ptrAt(store), ValueArrayHdrSize)
	for i := range va.InitLen {
		if k := i >> CardShift; cards != nil && cards[k>>3]&(1<<(k&7)) != 0 {
			continue
		}
		c.v.VisitValue(*(*Value)(unsafe.Add(base, uintptr(i)*ValueSize)))
		if c.bad != RefNull {
			c.in = fmt.Sprintf("slot %d", i)
			if cards != nil {
				c.in += ", whose card is clean,"
			}
			return
		}
	}
}

// table looks at the table of the owner's properties, which is an object of
// its own (scanObjectVals).
func (c *remembered) table(store Ref) {
	if c.visit(store); c.bad != RefNull {
		if c.in == "" {
			c.in = "its table of properties"
		}
		return
	}
	if c.slots(store); c.bad != RefNull && !strings.HasPrefix(c.in, "property ") {
		c.in = "property " + c.in + fmt.Sprintf(" of its table %#x", store)
	}
}

// visit is what the visitor calls with each reference.
func (c *remembered) visit(ref Ref) {
	if c.bad == RefNull && ref != RefNull && !isImmortal(ref) && (c.h.Poisoned(ref) || c.h.IsYoung(ref)) {
		c.bad = ref
	}
}

// report fails if something was found of what was just walked.
func (c *remembered) report() {
	if c.bad == RefNull {
		return
	}
	what := "the young"
	if c.h.Poisoned(c.bad) {
		what = "the freed"
	}
	in := c.in
	if in == "" && c.owner != RefNull {
		in = c.payloadField()
	}
	if in == "" {
		in = "it"
	}
	desc := "poison"
	if !c.h.Poisoned(c.bad) {
		desc = fmt.Sprintf("kind %d, %d bytes", c.h.Header(c.bad).Kind, c.h.AllocSize(c.bad))
	}
	c.fail(fmt.Sprintf("has %s object %#x (%s) in %s, and no barrier told of it", what, c.bad, desc, in))
}

// fail notes what was found wrong with what is walked.
func (c *remembered) fail(what string) {
	var who string
	switch {
	case c.owner != RefNull:
		hdr := c.h.Header(c.owner)
		who = fmt.Sprintf("the old object %#x (kind %d, %d bytes%s)", c.owner, hdr.Kind, c.h.AllocSize(c.owner), c.payloadType())
	case c.rec != recordRef{}:
		s := &c.h.records[c.rec.table].slots[c.rec.id]
		who = fmt.Sprintf("the record %d of table %d (%T), which is not touched,", c.rec.id, c.rec.table, s.rec)
	default:
		who = "the heap"
	}
	c.bad, c.in = RefNull, ""
	c.found = append(c.found, who+" "+what)
}

// payload is the owner's Go side, if it has one that is traced.
func (c *remembered) payload() Payload {
	if hdr := c.h.Header(c.owner); hdr.HasExtern() {
		if s := c.h.externOf(c.owner, hdr); s != nil {
			p, _ := s.Data.(Payload)
			return p
		}
	}
	return nil
}

func (c *remembered) payloadType() string {
	if p := c.payload(); p != nil {
		return fmt.Sprintf(", with a %T", p)
	}
	return ""
}

// payloadField says that bad is in the owner's payload, and by which of its
// fields where the field itself has it.
func (c *remembered) payloadField() string {
	p := c.payload()
	if p == nil {
		return ""
	}
	found := false
	p.TracePayload(&Visitor{h: c.h, remembered: c, onVisitRef: func(ref Ref) { found = found || ref == c.bad }})
	if !found {
		return ""
	}
	in := fmt.Sprintf("its %T", p)
	rv := reflect.ValueOf(p)
	if rv.Kind() != reflect.Pointer || rv.Type().Elem().Kind() != reflect.Struct {
		return in
	}
	base, t := rv.UnsafePointer(), rv.Type().Elem()
	for i := range t.NumField() {
		f := t.Field(i)
		for at := f.Offset; at+4 <= f.Offset+f.Type.Size(); at += 4 {
			val := at%8 == 0 && at+8 <= f.Offset+f.Type.Size()
			switch {
			case f.Type.Size()%8 != 0 || f.Type.Align() == 4:
				if *(*Ref)(unsafe.Add(base, at)) == c.bad {
					return in + "'s field " + f.Name
				}
			case val:
				if v := *(*Value)(unsafe.Add(base, at)); v.IsHeapRef() && v.Ref() == c.bad {
					return in + "'s field " + f.Name
				}
			}
		}
	}
	return in + ", behind a pointer"
}

// dataOf is the pointer of the interface p, which says which payload it is.
func dataOf(p Payload) unsafe.Pointer { return (*[2]unsafe.Pointer)(unsafe.Pointer(&p))[1] }
