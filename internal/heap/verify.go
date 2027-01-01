package heap

import (
	"fmt"
	"strings"
	"unsafe"
)

// VerifyMinor performs an independent full-heap reachability trace from roots
// (ignoring sticky marks and the remembered set) and verifies that every
// strongly reachable object (including ephemeron fixed-point discoveries) is
// live under the minor GC's marks BEFORE weak clearing.
func (h *Heap) VerifyMinor() {
	seen := make(map[Ref]bool, 256)
	from := make(map[Ref]referrer, 256)
	by := referrer{root: "a stack of values"}
	var work []Ref
	var ephs []Ref

	mark := func(ref Ref) {
		if ref == RefNull || seen[ref] {
			return
		}
		seen[ref] = true
		from[ref] = by
		hdr := h.Header(ref)
		if hdr.Kind == KindEphemeronTable {
			ephs = append(ephs, ref)
			return
		}
		work = append(work, ref)
	}

	v := &Visitor{
		h:          h,
		isMajor:    true,
		onVisitRef: mark,
	}
	h.verifyRecordSeen = make(map[recordRef]bool, 32)
	h.verifyRecordWork = h.verifyRecordWork[:0]
	defer func() {
		h.verifyRecordSeen = nil
		h.verifyRecordWork = h.verifyRecordWork[:0]
	}()

	for _, st := range h.stacks {
		st.prepareAndTrace(v, false)
	}
	by.root = "a handle"
	h.prepareAndTraceHandles(v, false)
	by.root = "a root of the host"
	h.traceHostRoots(v)
	by.root = "the runtime's roots"
	if h.TraceRoots != nil {
		h.TraceRoots(v)
	}
	by.root = "a traced reference"
	h.traceNewTracedRefsMinor(v)
	drain := func() {
		for len(work) > 0 || len(h.verifyRecordWork) > 0 {
			for len(work) > 0 {
				n := len(work) - 1
				ref := work[n]
				work = work[:n]
				by = referrer{ref: ref}
				h.scan(ref, v)
			}
			for len(h.verifyRecordWork) > 0 {
				n := len(h.verifyRecordWork) - 1
				rr := h.verifyRecordWork[n]
				h.verifyRecordWork = h.verifyRecordWork[:n]
				s := &h.records[rr.table].slots[rr.id]
				by = referrer{rec: rr, isRec: true}
				if s.inUse && s.rec != nil {
					s.rec.TraceRecord(v)
				}
			}
		}
	}
	drain()

	// Independent ephemeron fixed point using `seen` as liveness.
	for len(ephs) > 0 {
		before := len(seen)
		for _, tbl := range ephs {
			by = referrer{ref: tbl}
			va := h.ValueArrayHeader(tbl)
			pairs := va.InitLen / 2
			base := unsafe.Add(h.cage.ptrAt(tbl), ValueArrayHdrSize)
			for i := uint32(0); i < pairs; i++ {
				k := *(*Value)(unsafe.Add(base, uintptr(2*i)*ValueSize))
				if !k.IsHeapRef() {
					continue
				}
				if seen[k.Ref()] {
					val := *(*Value)(unsafe.Add(base, uintptr(2*i+1)*ValueSize))
					if val.IsHeapRef() {
						mark(val.Ref())
					}
				}
			}
		}
		drain()
		if len(seen) == before {
			break
		}
	}

	var missing []Ref
	for ref := range seen {
		if !h.IsLive(ref) {
			missing = append(missing, ref)
		}
	}
	if len(missing) > 0 {
		if h.OnMinorVerify != nil {
			h.OnMinorVerify(missing)
			return
		}
		panic(fmt.Sprintf("heap: VerifyMinor found %d strongly reachable unmarked object(s), first=%#x, %s", len(missing), missing[0], h.describe(missing[0], from)))
	}
}

// referrer is what VerifyMinor found an object by: another, a record or, where
// it is neither, the roots of a name.
type referrer struct {
	ref   Ref
	rec   recordRef
	isRec bool
	root  string
}

// describe says what ref is and what refers to it, up to the roots.
func (h *Heap) describe(ref Ref, from map[Ref]referrer) string {
	var b strings.Builder
	for range 8 {
		hdr := h.Header(ref)
		fmt.Fprintf(&b, "%#x (kind %d, %d bytes, live %v)", ref, hdr.Kind, h.AllocSize(ref), h.IsLive(ref))
		by, ok := from[ref]
		switch {
		case !ok:
			return b.String()
		case by.isRec:
			s := &h.records[by.rec.table].slots[by.rec.id]
			fmt.Fprintf(&b, " of the record %d of table %d (%T, touched %v)", by.rec.id, by.rec.table, s.rec, s.touched)
			return b.String()
		case by.ref == RefNull:
			b.WriteString(" of " + by.root)
			return b.String()
		}
		b.WriteString(" of ")
		ref = by.ref
	}
	return b.String()
}

// VerifyHeap checks post-GC heap invariants across all strongly reachable objects:
//   - Every reachable object lies within valid mapped storage (mappingDir on 32-bit).
//   - Every non-LOS live object has all of its covered lines marked.
//   - A scan of Go's stack finds where every one of those begins (noteStart).
//   - Every one of them has the color of the live: what a collection leaves is
//     old, so that a young one is one it freed. Whether a store since was
//     remembered is what VerifyMinor finds, at the next minor collection.
//   - Every live FlagHasExtern object holds a live handle in externTable.
//   - Every element, property and cell holds a value of a kind that is made
//     (Value.isMade): above all no number but a float64.
//   - An object that counts elements has a store with as many (verifyElems).
//   - A layout that is one object's own is no other's (OwnLayout).
func (h *Heap) VerifyHeap() {
	// What it notes is kept from one look to the next: a limit on a script's memory
	// goes by all that Go's heap allocates, and would be measured for these alone.
	kept := &h.verified
	seen, count := &kept.refs, 0
	for _, t := range seen.tables {
		if t != nil {
			clear(t[:])
		}
	}
	if kept.layouts == nil {
		kept.layouts = make(map[uint32]Ref)
	}
	clear(kept.layouts)
	work := kept.work[:0]
	var ephs []Ref

	mark := func(ref Ref) {
		if ref == RefNull || seen.has(ref) {
			return
		}
		if !h.cage.validateRange(ref, HeaderSize) {
			panic(fmt.Sprintf("heap: VerifyHeap ref %#x outside mapped storage", ref))
		}
		sz := h.AllocSize(ref)
		if !h.cage.validateRange(ref, sz) {
			panic(fmt.Sprintf("heap: VerifyHeap ref %#x extent %d outside mapped storage", ref, sz))
		}
		hdr := h.Header(ref)
		if !h.isLiveHeader(hdr) {
			panic(fmt.Sprintf("heap: VerifyHeap reachable ref %#x (kind=%d) is not live (flags=%#x, liveColor=%d)", ref, hdr.Kind, hdr.Flags, h.liveColor))
		}
		if !hdr.IsLarge() && hdr.Color() != ColorImmortal {
			addr := h.cage.addrOf(ref)
			off := addr & BlockMask
			blkHdr := (*blockHeader)(unsafe.Add(h.cage.ptrAt(ref), -int(off)))
			first := int(off >> LineShift)
			last := int((off + uintptr(sz) - 1) >> LineShift)
			for l := first; l <= last; l++ {
				if blkHdr.lineMarks[l] == 0 {
					panic(fmt.Sprintf("heap: VerifyHeap live ref %#x line %d unmarked (range %d..%d)", ref, l, first, last))
				}
			}
			if h.goStack.on && !h.startNoted(ref) {
				panic(fmt.Sprintf("heap: VerifyHeap live ref %#x (kind=%d) is not among those a scan of the stack finds", ref, hdr.Kind))
			}
		}
		if hdr.HasExtern() {
			// Its slot is one of the table's, in use and its own.
			s := h.externOf(ref, hdr)
			if s != nil {
				s = h.externs.owned(uint64(uintptr(unsafe.Pointer(s))), ref)
			}
			if s == nil || h.externs.slot(s.handle) != s {
				panic(fmt.Sprintf("heap: VerifyHeap live ref %#x (kind=%d flags=%#x aux16=%#x) has no payload of its own in the table",
					ref, hdr.Kind, hdr.Flags, hdr.Aux16))
			}
		}
		if h.SharesExtern(ref) {
			// Its template's slot, which a live template's record keeps.
			f := h.FunctionHeader(ref)
			if h.externs.owned(f.Extern, RefNull) == nil || f.Template == 0 {
				panic(fmt.Sprintf("heap: VerifyHeap live function %#x of template %d shares no payload of the table's", ref, f.Template))
			}
		}
		h.verifyWords(ref, hdr)
		h.verifyElems(ref, hdr)
		if h.OwnLayout != nil && hdr.Kind < 64 && hdr.Aux32 != NoLayout && h.OwnLayout(hdr.Aux32) {
			if of, ok := kept.layouts[hdr.Aux32]; ok {
				// What gave the second its layout, some time since the last look, nothing
				// says any more: what both are has to do.
				panic(fmt.Sprintf("heap: VerifyHeap refs %#x (kind=%d) and %#x (kind=%d) have both the layout %d (%v), which is one object's own",
					of, h.Header(of).Kind, ref, hdr.Kind, hdr.Aux32, h.GetRecord(RecordShape, hdr.Aux32)))
			}
			kept.layouts[hdr.Aux32] = ref
		}
		seen.add(ref)
		count++
		if hdr.Kind == KindEphemeronTable {
			ephs = append(ephs, ref)
			return
		}
		work = append(work, ref)
	}

	v := &Visitor{
		h:          h,
		isMajor:    true,
		onVisitRef: mark,
	}
	if kept.records == nil {
		kept.records = make(map[recordRef]bool, 32)
	}
	clear(kept.records)
	h.verifyRecordSeen = kept.records
	h.verifyRecordWork = h.verifyRecordWork[:0]
	defer func() {
		h.verifyRecordSeen = nil
		kept.work = work[:0]
		h.verifyRecordWork = h.verifyRecordWork[:0]
	}()
	for _, st := range h.stacks {
		st.prepareAndTrace(v, false)
	}
	h.prepareAndTraceHandles(v, false)
	h.traceHostRoots(v)
	if h.TraceRoots != nil {
		h.TraceRoots(v)
	}
	h.traceNewTracedRefsMinor(v)
	drain := func() {
		for len(work) > 0 || len(h.verifyRecordWork) > 0 {
			for len(work) > 0 {
				n := len(work) - 1
				ref := work[n]
				work = work[:n]
				h.scan(ref, v)
			}
			for len(h.verifyRecordWork) > 0 {
				n := len(h.verifyRecordWork) - 1
				rr := h.verifyRecordWork[n]
				h.verifyRecordWork = h.verifyRecordWork[:n]
				s := &h.records[rr.table].slots[rr.id]
				if s.inUse && s.rec != nil {
					s.rec.TraceRecord(v)
				}
			}
		}
	}
	drain()

	for len(ephs) > 0 {
		before := count
		for _, tbl := range ephs {
			va := h.ValueArrayHeader(tbl)
			pairs := va.InitLen / 2
			base := unsafe.Add(h.cage.ptrAt(tbl), ValueArrayHdrSize)
			for i := uint32(0); i < pairs; i++ {
				k := *(*Value)(unsafe.Add(base, uintptr(2*i)*ValueSize))
				if k.IsHeapRef() && seen.has(k.Ref()) {
					val := *(*Value)(unsafe.Add(base, uintptr(2*i+1)*ValueSize))
					if val.IsHeapRef() {
						mark(val.Ref())
					}
				}
			}
		}
		drain()
		if count == before {
			break
		}
	}
}

// verified is what VerifyHeap keeps for its next look.
type verified struct {
	refs    refSet
	work    []Ref
	records map[recordRef]bool
	layouts map[uint32]Ref // the object that has each layout which is one object's own
}

// verifyWords panics for a word in an array, a property store or a closed cell
// that is no value anyone makes.
func (h *Heap) verifyWords(ref Ref, hdr *Header) {
	var words []Value
	switch hdr.Kind {
	case KindValueArray, KindPropStore, KindEphemeronTable:
		if n := h.ValueArrayHeader(ref).InitLen; n != 0 {
			words = unsafe.Slice(h.ValueArraySlotPtr(ref, 0), n)
		}
	case KindCell:
		words = []Value{h.ReadCell(ref)}
	}
	for i, v := range words {
		if !v.isMade() {
			panic(fmt.Sprintf("heap: VerifyHeap live ref %#x (kind=%d) holds the word %#x at %d, which is no value", ref, hdr.Kind, uint64(v), i))
		}
	}
}

// verifyElems panics for an object that has fewer elements than it counts. The
// JIT's code asks for an index whether it is below the count, and then reads the
// element without asking whether there is a store.
func (h *Heap) verifyElems(ref Ref, hdr *Header) {
	switch hdr.Kind {
	case KindArray, KindFunction, KindExotic:
	case KindObject:
		if hdr.Aux16&ObjFlagHasExt == 0 {
			return // its values lie where another has its elements' word
		}
	default:
		return
	}
	at, n := h.objElemsFields(ref)
	if *n == 0 {
		return
	}
	if *at == RefNull {
		panic(fmt.Sprintf("heap: VerifyHeap live ref %#x (kind=%d) counts %d elements and has no store", ref, hdr.Kind, *n))
	}
	if store := h.ValueArrayHeader(h.ElemStoreRef(*at)); store.InitLen < *n || store.AllocCap < store.InitLen {
		panic(fmt.Sprintf("heap: VerifyHeap live ref %#x (kind=%d) counts %d elements, of a store of %d with room for %d", ref, hdr.Kind, *n, store.InitLen, store.AllocCap))
	}
}
