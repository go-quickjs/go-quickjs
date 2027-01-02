package heap

import (
	"runtime"
	"slices"
	"unsafe"
)

// Walk visits what the heap's roots lead to, a step at a time, for whoever
// draws the graph of it: a snapshot of the heap for DevTools. It is the walk by
// which the collector is checked (VerifyMinor), so that what the collector
// reaches, the walk reaches. It marks nothing and writes nothing, and is good
// until the next safepoint.
type Walk struct {
	h *Heap
	v Visitor
}

// NewWalk is a walk that calls ref with each object, and record with each
// record, that a call of one of its methods meets, as often as it meets it.
func (h *Heap) NewWalk(ref func(Ref), record func(table RecordTable, id uint32)) *Walk {
	return &Walk{h: h, v: Visitor{h: h, isMajor: true, onVisitRef: ref, onRecord: record}}
}

// Stacks visits the values of the frames that run.
func (w *Walk) Stacks() {
	for _, st := range w.h.stacks {
		st.prepareAndTrace(&w.v, false)
	}
}

// Handles visits what Go code holds for as long as it runs.
func (w *Walk) Handles() { w.h.prepareAndTraceHandles(&w.v, false) }

// HostRoots visits the values the host holds.
func (w *Walk) HostRoots() { w.h.traceHostRoots(&w.v) }

// Roots visits every other root, the runtime's own.
func (w *Walk) Roots() {
	if w.h.TraceRoots != nil {
		w.h.TraceRoots(&w.v)
	}
	w.h.traceNewTracedRefsMinor(&w.v)
}

// Object visits what ref refers to: of a table of weak keys nothing (Pairs).
func (w *Walk) Object(ref Ref) { w.h.scan(ref, &w.v) }

// Record visits what the record (table, id) refers to.
func (w *Walk) Record(table RecordTable, id uint32) {
	if s := &w.h.records[table].slots[id]; s.inUse && s.rec != nil {
		s.rec.TraceRecord(&w.v)
	}
}

// Pairs calls f with each key that is an object, and its value, of the table of
// weak keys ref: the value is held only where both the table and the key are.
func (w *Walk) Pairs(ref Ref, f func(key Ref, val Value)) {
	va := w.h.ValueArrayHeader(ref)
	base := unsafe.Add(w.h.cage.ptrAt(ref), ValueArrayHdrSize)
	for i := uintptr(0); i+1 < uintptr(va.InitLen); i += 2 {
		if k := *(*Value)(unsafe.Add(base, i*ValueSize)); k.IsHeapRef() {
			f(k.Ref(), *(*Value)(unsafe.Add(base, (i+1)*ValueSize)))
		}
	}
}

// RecordsOf calls f with each record of the table.
func (h *Heap) RecordsOf(table RecordTable, f func(id uint32, rec Record)) {
	for id, s := range h.records[table].slots {
		if s.inUse && s.rec != nil {
			f(uint32(id), s.rec)
		}
	}
}

// StoresOf is where the elements and the properties of the object obj lie that
// are not in it, RefNull for none.
func (h *Heap) StoresOf(obj Ref) (elems, props Ref) {
	hdr := h.Header(obj)
	if hdr.Kind != KindObject || hdr.Aux16&ObjFlagHasExt != 0 {
		elems = h.ObjElemsStore(obj)
	}
	if o := h.ObjectHeader(obj); o.Valn == 255 && o.Vals != RefNull {
		props = h.cage.refOf(h.cage.addrOf(o.Vals) - ValueArrayHdrSize)
	}
	return elems, props
}

// RopeOf is what the string ref, a rope, is made of, or in its first what one
// that has been made flat is.
func (h *Heap) RopeOf(ref Ref) (left, right Ref) {
	s := (*ConsStringObj)(h.cage.ptrAt(ref))
	return s.Left, s.Right
}

// AppendString appends the text of the string ref to b, the bytes that CopyGo gives, and
// returns the longer slice. It writes none of b's own bytes, and b grows once at the most.
func (h *Heap) AppendString(b []byte, ref Ref) []byte {
	if ref == RefNull {
		return b
	}
	if s, ok := h.StringFlatView(ref); ok {
		b = append(b, s...)
	} else {
		at, n := len(b), int((*StringHeader)(h.cage.ptrAt(ref)).ByteLen)
		b = slices.Grow(b, n)[:at+n]
		h.writeStringBytesEnd(b[at:], ref)
	}
	runtime.KeepAlive(h.cage.owner)
	return b
}

// PayloadBytes is what the payload of ref's own is charged for, 0 without one.
func (h *Heap) PayloadBytes(ref Ref) uint64 {
	if s := h.externOf(ref, h.Header(ref)); s != nil {
		return s.bytes
	}
	return 0
}

// RefIndex numbers the 16 bytes of the heap that ref begins in, where no other
// object begins, and half says in which half of them: RefAt has it back of both.
func RefIndex(ref Ref) (index, half uint32) {
	at := uint64(ref) << refShift
	return uint32(at >> 4), uint32(at >> 3 & 1)
}

// RefAt is the reference that RefIndex numbers so.
func RefAt(index, half uint32) Ref {
	return Ref((uint64(index)<<4 | uint64(half)<<3) >> refShift)
}
