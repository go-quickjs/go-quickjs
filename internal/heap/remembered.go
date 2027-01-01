package heap

import (
	"fmt"
	"reflect"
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
//   - weak edges, which TracePayload and TraceRecord do not visit: the caches
//     and the JIT's lists have checks of their own (OnBeforeMinor). An
//     ephemeron table's are walked, since the collection reads its cards;
//   - the process's immortal objects, whose pages are read only.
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
	for _, o := range h.spans.objs {
		c.object(o.ref)
	}
	for _, l := range [2][]*losEntry{h.oldLOS, h.youngLOS} {
		for _, e := range l {
			c.object(e.ref)
		}
	}
	c.owner = RefNull
	for table := range h.records {
		for id := 1; id < len(h.records[table].slots); id++ {
			s := &h.records[table].slots[id]
			c.rec = recordRef{RecordTable(table), uint32(id)}
			if !s.inUse || s.rec == nil || c.touched[c.rec] || c.records[c.rec] {
				continue
			}
			s.rec.TraceRecord(&c.v)
			c.report()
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
	return c.found
}

// object looks at the object ref, unless it is young.
func (c *remembered) object(ref Ref) {
	h, hdr := c.h, c.h.Header(ref)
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
			return
		}
		h.scan(ref, &c.v)
	}
	c.report()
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
