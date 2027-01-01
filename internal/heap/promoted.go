package heap

import "unsafe"

// What a minor collection keeps while a mark in steps is open counts as reached by
// it. The minor collection looks at each reference of it in any case: what is young
// it keeps, which counts too, and what the mark has yet to come to, old objects and
// the layouts and other records, it gives the mark (stepMark.noted, visitRecord). So
// that is scanned once, and little of it would not have been reached: most is new
// and lives.
//
// Only what is of a kind whose scan is all here counts (promotable). What has a
// payload of Go's, an exotic object, a symbol or a table of weak keys names things
// that a major collection alone asks for. It gets the color of what the mark has not
// reached, and where something that counts refers to it the mark is given it, like any
// old object.
//
// So what counts as reached refers only to what does, or is noted (checkReached says
// it in full, and looks), and the mark hears of a later write by the barrier. What
// dies behind the mark stays until the next major collection ends, as all does that
// the mark has reached.

// promotable reports whether what has the header hdr counts as reached once a
// minor collection has kept it, and leaf whether it refers to nothing.
func promotable(hdr *Header) (ok, leaf bool) {
	if hdr.Flags&FlagHasExtern != 0 {
		return false, false
	}
	switch hdr.Kind {
	case KindObject:
		return (*ObjectHeader)(unsafe.Pointer(hdr)).Aux16&ObjFlagHasExt == 0, false
	case KindArray, KindFunction, KindValueArray, KindPropStore, KindCell, KindConsString, KindThinString, KindSliceString:
		return true, false
	case KindFlatASCIIString, KindRawArray, KindHeapBigInt:
		return true, true
	}
	return false, false
}

// promotions is a batch of references that things which count as reached hold.
type promotions struct {
	h    *Heap
	v    *Visitor
	n    int
	refs [64]Ref
}

func (b *promotions) put(ref Ref) {
	b.refs[b.n&63] = ref
	if b.n++; b.n == 64 {
		b.flush()
	}
}

func (b *promotions) value(val Value) {
	if val.IsHeapRef() {
		b.put(val.Ref())
	} else if val.IsRecordNumber() {
		table, id := val.Record()
		b.h.visitRecord(table, id, b.v)
	}
}

// counted is that n objects of so many bytes count as reached.
func (b *promotions) counted(bytes, n uint64) {
	b.v.promoted += bytes
	b.h.steps.promoted += bytes
	b.h.steps.liveCount += n
}

// drainPromoted scans what the minor collection v has kept, with a mark open.
func (h *Heap) drainPromoted(v *Visitor) {
	reached := h.alsoLive
	h.roomForStarts()
	shapes, gen := h.records[RecordShape].slots, h.recordMarkGen
	b := promotions{h: h, v: v}
	// Most of what the values of an object refer to is told from here; the rest,
	// and all in a heap that is checked, goes by flush.
	fast := is64Bit == 1 && !h.lists()
	m, base, firstRef, taken := &h.steps, h.cage.basePtr, h.cage.firstRef, h.taken
	var starts, reachedStarts []uint64
	if h.goStack.on {
		// Both have room for every block there is (beginGoStack, roomForStarts), and a
		// collection makes none: no start is left out for want of it, as VerifyHeap
		// looks. They are cut to one length for the compiler's sake.
		starts, reachedStarts = h.goStack.starts, m.starts
		reachedStarts = reachedStarts[:min(len(starts), len(reachedStarts))]
		starts = starts[:len(reachedStarts)]
	}
	var bytes, count uint64
	h.waiting.ready()
	for {
		n := len(h.worklist) - 1
		if n < 0 {
			if b.n == 0 {
				b.counted(bytes, count)
				v.liveBytes += bytes
				v.liveCount += count
				return
			}
			b.flush()
			continue
		}
		ref := h.worklist[n]
		h.worklist = h.worklist[:n]
		if h.waiting.left != 0 {
			h.waiting.wake(ref, v)
		}
		hdr := h.Header(ref)
		if hdr.Color() != reached {
			if ok, _ := promotable(hdr); !ok {
				h.scan(ref, v)
				continue
			}
			sz := h.AllocSize(ref)
			h.reachPromoted(ref, hdr, uintptr(sz))
			b.counted(sz, 1)
		}
		// What a mark asks for besides is given it by visitRecord.
		v.notes = true
		ptr := unsafe.Pointer(hdr)
		var vals unsafe.Pointer
		cnt := 0
		switch hdr.Kind {
		case KindObject, KindArray, KindFunction:
			oh := (*ObjectHeader)(ptr)
			if id := oh.Aux32; id != 0 && (id >= uint32(len(shapes)) || shapes[id].mark != gen) {
				h.visitRecord(RecordShape, id, v)
			}
			size := uintptr(ObjectHdrSize)
			elems := RefNull
			switch hdr.Kind {
			case KindArray:
				size, elems = ArrayHdrSize, (*ArrayHeader)(ptr).Elems
			case KindFunction:
				fn := (*FunctionHeader)(ptr)
				if fn.Realm != 0 {
					h.visitRecord(RecordRealm, fn.Realm, v)
				}
				if fn.Template != 0 {
					h.visitRecord(RecordTemplate, fn.Template, v)
				}
				capBytes := uintptr(FunctionCaptureBytes(fn.FuncFlags, fn.Extra16))
				size, elems = FunctionHdrSize+capBytes, fn.Elems
				caps := unsafe.Add(ptr, FunctionHdrSize)
				for i, n := uintptr(1), uintptr(FunctionValues(fn.FuncFlags, fn.Extra16)); i <= n; i++ {
					b.value(*(*Value)(unsafe.Add(caps, capBytes-i*ValueSize)))
				}
				for i, n := 0, FunctionCaptures(fn.FuncFlags, fn.Extra16); i < n; i++ {
					if c := *(*Ref)(unsafe.Add(caps, uintptr(i)*CaptureRefSize)); c != RefNull {
						b.put(c)
					}
				}
			}
			if elems != RefNull {
				b.put(h.cage.refOf(h.cage.addrOf(elems) - ValueArrayHdrSize))
			}
			if oh.Vals != RefNull {
				if at := h.cage.addrOf(oh.Vals); at != h.cage.addrOf(ref)+size {
					b.put(h.cage.refOf(at - ValueArrayHdrSize))
				} else {
					vals, cnt = unsafe.Add(ptr, size), int(oh.Valn)
				}
			}
		case KindValueArray, KindPropStore:
			vals, cnt = unsafe.Add(ptr, ValueArrayHdrSize), int((*ValueArrayHeader)(ptr).InitLen)
		case KindCell:
			if c := (*CellHeader)(ptr); c.Aux16&CellOpen == 0 {
				b.value(c.Value)
			}
		case KindConsString, KindThinString:
			cs := (*ConsStringObj)(ptr)
			b.put(cs.Left)
			b.put(cs.Right)
		case KindSliceString:
			ss := (*SliceStringObj)(ptr)
			b.put(ss.Parent)
			b.put(ss.Units16)
		}
		for ; cnt > 0; cnt-- {
			val := *(*Value)(vals)
			vals = unsafe.Add(vals, ValueSize)
			if val.IsHeapRef() {
				ref := val.Ref()
				if !fast || ref == RefNull {
					b.put(ref)
					continue
				}
				if b := uintptr(ref-firstRef) >> (15 - refShift); b < uintptr(len(taken)) && !taken[b] {
					// inOldBlock
					if at := &m.told[ref%toldRefs]; *at != ref {
						*at = ref
						m.noted = append(m.noted, ref)
					}
					continue
				}
				ptr := unsafe.Add(base, uintptr(ref)<<refShift)
				hdr := (*Header)(ptr)
				flags := hdr.Flags
				if c := flags & ColorMask; c != ColorYoung {
					if c != reached && c != ColorImmortal {
						m.noted = append(m.noted, ref)
					}
					continue
				}
				var sz uintptr
				push := true
				switch {
				case flags&(FlagHasExtern|FlagLargeObj|FlagCarded) != 0:
					b.put(ref)
					continue
				case hdr.Kind == KindObject && (*ObjectHeader)(ptr).Aux16&ObjFlagHasExt == 0:
					sz = ObjectHdrSize + uintptr((*ObjectHeader)(ptr).InlineCap)*ValueSize
				case hdr.Kind == KindFlatASCIIString:
					sz = uintptr(alignUp64(uint64(StringHdrSize)+uint64((*StringHeader)(ptr).ByteLen), 8))
					push = false
				case hdr.Kind == KindArray:
					sz = ArrayHdrSize + uintptr((*ArrayHeader)(ptr).InlineCap)*ValueSize
				default:
					b.put(ref)
					continue
				}
				hdr.Flags = flags&^FlagLogged | reached
				off := uintptr(ref) << refShift & BlockMask
				blk := (*blockHeader)(unsafe.Add(ptr, -int(off)))
				l, last := off>>LineShift, (off+sz-1)>>LineShift
				blk.lineMarks[l] |= lineReached | 1
				for l < last {
					l++
					blk.lineMarks[l] |= lineReached | 1
				}
				if i := uint32(ref-firstRef) >> 6; int(i) < len(reachedStarts) {
					bit := uint64(1) << (ref & 63)
					starts[i] |= bit
					reachedStarts[i] |= bit
				}
				bytes += uint64(sz)
				count++
				if push {
					h.worklist = append(h.worklist, ref)
				}
			} else if val.IsRecordNumber() {
				table, id := val.Record()
				h.visitRecord(table, id, v)
			} else if cnt > numbersLeast && val.IsNumber() {
				k := numbersFrom(vals, cnt-1)
				vals, cnt = unsafe.Add(vals, k*ValueSize), cnt-k
			}
		}
		v.notes = false
	}
}

// reachPromoted has the open mark have reached ref, of sz bytes.
func (h *Heap) reachPromoted(ref Ref, hdr *Header, sz uintptr) {
	hdr.Flags = hdr.Flags&^(ColorMask|FlagLogged) | h.alsoLive
	if hdr.Flags&FlagLargeObj == 0 {
		ptr := unsafe.Pointer(hdr)
		off := h.cage.addrOf(ref) & BlockMask
		blk := (*blockHeader)(unsafe.Add(ptr, -int(off)))
		l, last := off>>LineShift, (off+sz-1)>>LineShift
		blk.lineMarks[l] |= lineReached | 1
		for l < last {
			l++
			blk.lineMarks[l] |= lineReached | 1
		}
	}
	if s := &h.goStack; s.on {
		h.noteStart(ref)
		if is64Bit == 0 {
			starts := s.starts
			s.starts = h.steps.starts
			h.noteStart(ref)
			s.starts = starts
		} else if at, i := h.steps.starts, uint32(ref-h.cage.firstRef)>>6; int(i) < len(at) {
			at[i] |= 1 << (ref & 63)
		}
	}
}

// flush keeps what is young of the batch, which counts as reached, and gives the
// open mark what it has not come to.
func (b *promotions) flush() {
	h, v := b.h, b.v
	m := &h.steps
	noted, work := m.noted, h.worklist
	reached, lists := h.alsoLive, h.lists()
	n := b.n
	b.n = 0
	var bytes, count uint64
	for _, ref := range b.refs[:n&127] {
		if ref == RefNull {
			continue
		}
		if lists {
			if err := h.CheckRef(ref); err != nil {
				panic(err)
			}
		} else if h.inOldBlock(ref) {
			if at := &m.told[ref%toldRefs]; *at != ref {
				*at = ref
				noted = append(noted, ref)
			}
			continue
		}
		hdr := h.Header(ref)
		c := hdr.Flags & ColorMask
		if c == reached || c == ColorImmortal {
			continue
		}
		if c != ColorYoung {
			noted = append(noted, ref)
			continue
		}
		ptr := unsafe.Pointer(hdr)
		var sz uintptr
		push := true
		if hdr.Flags&(FlagHasExtern|FlagLargeObj) != 0 {
			goto other
		}
		switch hdr.Kind {
		case KindObject:
			oh := (*ObjectHeader)(ptr)
			if oh.Aux16&ObjFlagHasExt != 0 {
				goto other
			}
			sz = ObjectHdrSize + uintptr(oh.InlineCap)*ValueSize
		case KindArray:
			sz = ArrayHdrSize + uintptr((*ArrayHeader)(ptr).InlineCap)*ValueSize
		case KindFlatASCIIString:
			sz = uintptr(alignUp64(uint64(StringHdrSize)+uint64((*StringHeader)(ptr).ByteLen), 8))
			push = false
		case KindFunction:
			fn := (*FunctionHeader)(ptr)
			sz = FunctionHdrSize + uintptr(FunctionCaptureBytes(fn.FuncFlags, fn.Extra16)) + uintptr(fn.InlineCap)*ValueSize
		case KindValueArray, KindPropStore:
			if hdr.IsCarded() {
				goto other
			}
			sz = ValueArrayHdrSize + uintptr((*ValueArrayHeader)(ptr).AllocCap)*ValueSize
		case KindCell:
			sz = CellSize
		default:
			goto other
		}
		h.reachPromoted(ref, hdr, sz)
		bytes += uint64(sz)
		count++
		if push {
			work = append(work, ref)
		}
		continue
	other:
		if ok, leaf := promotable(hdr); ok {
			sz = uintptr(h.AllocSize(ref))
			h.reachPromoted(ref, hdr, sz)
			bytes += uint64(sz)
			count++
			if !leaf {
				work = append(work, ref)
			}
			continue
		}
		h.worklist = work
		h.visit(ref, v)
		work = h.worklist
		noted = append(noted, ref)
	}
	m.noted, h.worklist = noted, work
	b.counted(bytes, count)
	v.liveBytes += bytes
	v.liveCount += count
}

// roomForStarts has the open mark's starts have room for all the blocks there are.
func (h *Heap) roomForStarts() {
	m := &h.steps
	if !h.goStack.on {
		return
	}
	if n := h.cage.numBlocks() * blockStarts; n > len(m.starts) {
		if look := &h.spans.look; len(m.starts) == 0 && n <= len(look.spare) {
			m.starts, look.spare = look.spare, nil
			clear(m.starts)
			return
		}
		if is64Bit == 0 && len(m.starts) == 0 {
			if m.starts = h.spareStarts(n); m.starts != nil {
				return
			}
		}
		m.starts = append(m.starts, make([]uint64, n+n/8-len(m.starts))...)
	}
}

// takeNoted has the open mark visit what the minor collection noted.
func (h *Heap) takeNoted(v *Visitor) {
	m := &h.steps
	if is64Bit == 1 && !h.lists() && len(m.noted) >= 2*aheadBatch {
		h.aheadFor = v
		for _, ref := range m.noted {
			h.put(ref)
		}
		h.markFound()
		h.markFound()
		h.aheadFor = nil
	} else {
		for _, ref := range m.noted {
			h.visit(ref, v)
		}
	}
	m.noted = m.noted[:0]
}
