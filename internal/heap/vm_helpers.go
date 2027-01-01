package heap

import "unsafe"

// VM object, property, element, symbol, cell, and record-word helpers
// built directly on StickyImmix headers and barriers.

// AllocObjectWithFlags allocates a KindObject with inlineCap inline slots and
// initial objFlags in Aux16.
func (h *Heap) AllocObjectWithFlags(shapeID uint32, inlineCap uint8, objFlags uint16) (Ref, error) {
	ref, err := h.AllocObject(shapeID, inlineCap)
	if err != nil {
		return RefNull, err
	}
	h.ObjectHeader(ref).Aux16 = objFlags
	return ref, nil
}

// AllocSymbolDesc allocates a 16-byte SymbolObj with description string Ref,
// symbol flags (SymFlagHasDesc, SymFlagRegistered), and atom ID.
func (h *Heap) AllocSymbolDesc(desc Ref, flags uint16, atom uint32) (Ref, error) {
	ref, err := h.AllocImmix(SymbolSize, KindSymbol)
	if err != nil {
		return RefNull, err
	}
	sym := (*SymbolObj)(h.cage.ptrAt(ref))
	sym.Aux16 = flags
	sym.Atom = atom
	sym.Desc = desc
	return ref, nil
}

// objInlineValsOffset returns the byte offset from obj's start to its inline
// property slots.
func (h *Heap) objInlineValsOffset(obj Ref, oh *ObjectHeader) uintptr {
	switch {
	case oh.Kind == KindObject:
		if oh.Aux16&ObjFlagHasExt != 0 {
			return ExoticHdrSize
		}
		return ObjectHdrSize
	case oh.Kind == KindArray:
		return ArrayHdrSize
	case oh.Kind == KindFunction:
		fn := h.FunctionHeader(obj)
		return FunctionHdrSize + uintptr(FunctionCaptureBytes(fn.FuncFlags, fn.Extra16))
	default:
		return ExoticHdrSize
	}
}

// ObjPropStoreRef returns the Ref of obj's out-of-line PropStore, or RefNull
// if properties are currently inline or empty.
func (h *Heap) ObjPropStoreRef(obj Ref) Ref {
	oh := h.ObjectHeader(obj)
	if oh.Vals == RefNull {
		return RefNull
	}
	valsAddr := h.cage.addrOf(oh.Vals)
	if valsAddr == h.cage.addrOf(obj)+h.objInlineValsOffset(obj, oh) {
		return RefNull
	}
	return h.cage.refOf(valsAddr - ValueArrayHdrSize)
}

// ElemStoreRef returns the Ref of the store whose first slot is at elems, an
// array's Elems.
func (h *Heap) ElemStoreRef(elems Ref) Ref {
	return elems - Ref(ValueArrayHdrSize>>refShift)
}

// ObjValsLen returns the number of initialized property slots on obj.
func (h *Heap) ObjValsLen(obj Ref) uint32 {
	oh := (*ObjectHeader)(h.cage.ptrAt(obj))
	if oh.Valn != 255 {
		return uint32(oh.Valn)
	}
	return (*ValueArrayHeader)(unsafe.Add(h.cage.ptrAt(oh.Vals), -ValueArrayHdrSize)).InitLen
}

// ObjValsCap returns the current property slot capacity of obj.
func (h *Heap) ObjValsCap(obj Ref) uint32 {
	oh := (*ObjectHeader)(h.cage.ptrAt(obj))
	if oh.Vals == RefNull {
		return 0
	}
	if oh.Valn != 255 {
		return uint32(oh.InlineCap)
	}
	return (*ValueArrayHeader)(unsafe.Add(h.cage.ptrAt(oh.Vals), -ValueArrayHdrSize)).AllocCap
}

// ObjStoreProp writes val into property slot idx of obj and runs the
// appropriate write barrier.
func (h *Heap) ObjStoreProp(obj Ref, idx uint32, val Value) {
	oh := h.ObjectHeader(obj)
	*(*Value)(unsafe.Add(h.cage.ptrAt(oh.Vals), uintptr(idx)*ValueSize)) = val
	if !val.IsHeapRef() {
		return
	}
	if oh.Valn == 255 {
		store := h.cage.refOf(h.cage.addrOf(oh.Vals) - ValueArrayHdrSize)
		if va := h.ValueArrayHeader(store); va.IsCarded() {
			h.ElementBarrier(store, va, idx)
			return
		}
	}
	if oh.Flags&FlagLogged == 0 {
		h.RememberOwner(obj)
	}
}

// ObjSetRecordRoom keeps in the header of obj, an ordinary object, the room
// the VM's record of its index keys is to be made with, which nothing in the
// heap reads.
func (h *Heap) ObjSetRecordRoom(obj Ref, n uint16) { h.ObjectHeader(obj).Extra16 = n }

// ObjRecordRoom is what ObjSetRecordRoom kept, or 0.
func (h *Heap) ObjRecordRoom(obj Ref) uint16 { return h.ObjectHeader(obj).Extra16 }

// ObjSetValn updates the initialized property count of obj. When shrinking,
// vacated slots are cleared to Undefined so no dead references remain.
func (h *Heap) ObjSetValn(obj Ref, newLen uint32) {
	oh := h.ObjectHeader(obj)
	if oh.Vals == RefNull {
		return
	}
	if oh.Valn != 255 {
		oldLen := uint32(oh.Valn)
		if newLen < oldLen {
			base := h.cage.ptrAt(oh.Vals)
			for i := newLen; i < oldLen; i++ {
				*(*Value)(unsafe.Add(base, uintptr(i)*ValueSize)) = Undefined
			}
		}
		oh.Valn = uint8(newLen)
		return
	}
	store := h.cage.refOf(h.cage.addrOf(oh.Vals) - ValueArrayHdrSize)
	va := h.ValueArrayHeader(store)
	oldLen := va.InitLen
	if newLen < oldLen {
		base := h.cage.ptrAt(oh.Vals)
		for i := newLen; i < oldLen; i++ {
			*(*Value)(unsafe.Add(base, uintptr(i)*ValueSize)) = Undefined
		}
	}
	va.InitLen = newLen
}

// ObjReserveProps ensures obj has room for at least needCap property slots,
// growing into a new out-of-line PropStore when needed and emptying what it leaves,
// so that dead references linger neither on the object nor in its old table.
func (h *Heap) ObjReserveProps(obj Ref, needCap uint32) error {
	curCap := h.ObjValsCap(obj)
	if needCap <= curCap {
		return nil
	}
	newCap := curCap * 2
	if newCap < 4 {
		newCap = 4
	}
	newCap = max(min(newCap, h.maxElems), needCap)
	store, err := h.AllocValueArray(KindPropStore, newCap)
	if err != nil {
		return err
	}
	oh := h.ObjectHeader(obj)
	oldLen := h.ObjValsLen(obj)
	va := h.ValueArrayHeader(store)
	dstAll := unsafe.Slice((*Value)(unsafe.Add(h.cage.ptrAt(store), ValueArrayHdrSize)), int(va.AllocCap))
	if oldLen > 0 {
		src := unsafe.Slice((*Value)(h.cage.ptrAt(oh.Vals)), int(oldLen))
		copy(dstAll[:oldLen], src)
		// Clear vacated inline slots so dead references cannot linger. A table that is
		// left has nothing in it: it may be old and hold what is young, of which the
		// barrier told as the object's, so that once the object has let go of that, a
		// minor collection frees it. A word of the stack may lead to the table still.
		if oh.Valn != 255 {
			for i := range src {
				src[i] = Undefined
			}
		} else {
			h.ValueArrayHeader(h.ObjPropStoreRef(obj)).InitLen = 0
		}
	}
	clear(dstAll[oldLen:])
	va.InitLen = oldLen
	h.SetObjectPropStore(obj, store)
	return nil
}

// ObjShrinkProps gives obj's table of properties back where it is apart and has
// room for four times what is in it, for one of twice that. Without the memory for
// another the table stays.
func (h *Heap) ObjShrinkProps(obj Ref) {
	if h.ObjectHeader(obj).Valn != 255 {
		return
	}
	n := h.ObjValsLen(obj)
	room := max(2*n, 4)
	if h.ObjValsCap(obj) < 2*room {
		return
	}
	store, err := h.AllocValueArray(KindPropStore, room)
	if err != nil {
		return
	}
	va, old := h.ValueArrayHeader(store), h.ObjPropStoreRef(obj)
	dst := unsafe.Slice((*Value)(unsafe.Add(h.cage.ptrAt(store), ValueArrayHdrSize)), int(va.AllocCap))
	copy(dst[:n], unsafe.Slice((*Value)(unsafe.Add(h.cage.ptrAt(old), ValueArrayHdrSize)), int(n)))
	clear(dst[n:])
	va.InitLen = n
	h.ValueArrayHeader(old).InitLen = 0 // as in ObjReserveProps
	h.SetObjectPropStore(obj, store)
}

// ObjAppendInlineFast appends val to an inline property slot of obj and
// updates its shapeID in one header lookup. Returns (newValn, true) on the
// inline fast path, or (0, false) if obj lacks inline room.
func (h *Heap) ObjAppendInlineFast(obj Ref, val Value, shapeID uint32) (uint8, bool) {
	oh := h.ObjectHeader(obj)
	if oh.Vals != RefNull && oh.Valn != 255 && oh.Valn < oh.InlineCap {
		idx := oh.Valn
		*(*Value)(unsafe.Add(h.cage.ptrAt(oh.Vals), uintptr(idx)*ValueSize)) = val
		oh.Valn = idx + 1
		oh.Aux32 = shapeID
		if oh.Flags&FlagLogged == 0 { // the layout's barrier too
			h.RememberOwner(obj)
		}
		return idx + 1, true
	}
	return 0, false
}

// ObjAppendPropInRoom appends val as a new property slot on obj, if obj has
// room for it, with the write barrier, and reports whether it did.
func (h *Heap) ObjAppendPropInRoom(obj Ref, val Value) bool {
	oh := h.ObjectHeader(obj)
	if oh.Vals == RefNull {
		return false
	}
	vals := h.cage.ptrAt(oh.Vals)
	if n := oh.Valn; n != 255 {
		if n >= oh.InlineCap {
			return false
		}
		*(*Value)(unsafe.Add(vals, uintptr(n)*ValueSize)) = val
		oh.Valn = n + 1
		if val.IsHeapRef() && oh.Flags&FlagLogged == 0 {
			h.RememberOwner(obj)
		}
		return true
	}
	va := (*ValueArrayHeader)(unsafe.Add(vals, -ValueArrayHdrSize))
	n := va.InitLen
	if n >= va.AllocCap {
		return false
	}
	*(*Value)(unsafe.Add(vals, uintptr(n)*ValueSize)) = val
	va.InitLen = n + 1
	if val.IsHeapRef() {
		if va.IsCarded() {
			h.ElementBarrier(h.ElemStoreRef(oh.Vals), va, n)
		} else if oh.Flags&FlagLogged == 0 {
			h.RememberOwner(obj)
		}
	}
	return true
}

// ObjAppendProp appends val as a new property slot on obj (growing to an
// out-of-line PropStore if needed) and fires the write barrier.
func (h *Heap) ObjAppendProp(obj Ref, val Value) (uint32, error) {
	if h.ObjAppendPropInRoom(obj, val) {
		return h.ObjValsLen(obj) - 1, nil
	}
	// Grow out-of-line PropStore while keeping obj and val rooted across GC.
	err := h.ObjReserveProps(obj, h.ObjValsLen(obj)+1)
	if err != nil {
		return 0, err
	}
	return h.ObjAppendProp(obj, val)
}

// ObjInsertProp inserts val at index pos (shifting [pos, n) up by one) on obj.
func (h *Heap) ObjInsertProp(obj Ref, pos uint32, val Value) error {
	oldLen := h.ObjValsLen(obj)
	if pos >= oldLen {
		_, err := h.ObjAppendProp(obj, val)
		return err
	}
	err := h.ObjReserveProps(obj, oldLen+1)
	if err != nil {
		return err
	}
	oh := h.ObjectHeader(obj)
	base := h.cage.ptrAt(oh.Vals)
	s := unsafe.Slice((*Value)(base), int(oldLen+1))
	copy(s[pos+1:], s[pos:oldLen])
	s[pos] = val
	if oh.Valn != 255 {
		oh.Valn = uint8(oldLen + 1)
		if oh.Flags&FlagLogged == 0 {
			h.RememberOwner(obj)
		}
		return nil
	}
	store := h.cage.refOf(h.cage.addrOf(oh.Vals) - ValueArrayHdrSize)
	va := h.ValueArrayHeader(store)
	va.InitLen = oldLen + 1
	if va.IsCarded() {
		// Shifting moved elements across card boundaries; mark affected cards.
		for i := pos; i <= oldLen; i++ {
			if s[i].IsHeapRef() {
				h.ElementBarrier(store, va, i)
			}
		}
	} else if oh.Flags&FlagLogged == 0 {
		h.RememberOwner(obj)
	}
	return nil
}

// --- Dense element helpers (KindArray, KindExotic..63, KindFunction, KindObject+HasExt) ---

// objElemsFields returns pointers to the Elems (+16) and Length (+20) fields
// shared by ArrayHeader, ExoticHeader, and FunctionHeader.
func (h *Heap) objElemsFields(obj Ref) (*Ref, *uint32) {
	ptr := h.cage.ptrAt(obj)
	return (*Ref)(unsafe.Add(ptr, 16)), (*uint32)(unsafe.Add(ptr, 20))
}

// ObjElemsStore returns the backing ValueArray Ref of obj's dense elements, or RefNull.
func (h *Heap) ObjElemsStore(obj Ref) Ref {
	ep, _ := h.objElemsFields(obj)
	if *ep == RefNull {
		return RefNull
	}
	return h.cage.refOf(h.cage.addrOf(*ep) - ValueArrayHdrSize)
}

// ObjElemsLen returns the dense element length of obj.
func (h *Heap) ObjElemsLen(obj Ref) uint32 {
	_, lp := h.objElemsFields(obj)
	return *lp
}

// ObjSetElems attaches a ValueArray store to obj, mirroring its InitLen into
// obj's Length field and firing the object barrier on obj.
func (h *Heap) ObjSetElems(obj Ref, store Ref) {
	ep, lp := h.objElemsFields(obj)
	if store == RefNull {
		*ep = RefNull
		*lp = 0
		return
	}
	va := h.ValueArrayHeader(store)
	*ep = h.cage.refOf(h.cage.addrOf(store) + ValueArrayHdrSize)
	*lp = va.InitLen
	h.ObjectBarrier(obj)
}

// ObjSetElemsLen updates obj's dense element length and its ValueArray's
// InitLen, clearing [newLen, oldLen) when shrinking.
func (h *Heap) ObjSetElemsLen(obj Ref, newLen uint32) {
	ep, lp := h.objElemsFields(obj)
	if *ep == RefNull {
		*lp = 0
		return
	}
	store := h.cage.refOf(h.cage.addrOf(*ep) - ValueArrayHdrSize)
	va := h.ValueArrayHeader(store)
	if newLen < va.InitLen {
		h.TruncateValueArray(store, newLen)
	} else {
		va.InitLen = newLen
	}
	*lp = newLen
}

// ObjStoreElem writes val into dense element slot idx of obj and runs the
// element barrier on obj's ValueArray store.
func (h *Heap) ObjStoreElem(obj Ref, idx uint32, val Value) {
	ep, _ := h.objElemsFields(obj)
	elems := h.cage.ptrAt(*ep)
	*(*Value)(unsafe.Add(elems, uintptr(idx)*ValueSize)) = val
	if val.IsHeapRef() {
		h.ElementBarrier(h.ElemStoreRef(*ep), (*ValueArrayHeader)(unsafe.Add(elems, -ValueArrayHdrSize)), idx)
	}
}

// ObjAppendElem appends val to obj's dense elements if their store is obj's
// own and has room, and reports whether it did.
func (h *Heap) ObjAppendElem(obj Ref, val Value) bool {
	ep, lp := h.objElemsFields(obj)
	if *ep == RefNull {
		return false
	}
	elems := h.cage.ptrAt(*ep)
	va := (*ValueArrayHeader)(unsafe.Add(elems, -ValueArrayHdrSize))
	n := *lp
	if va.IsShared() || n >= va.AllocCap {
		return false
	}
	*(*Value)(unsafe.Add(elems, uintptr(n)*ValueSize)) = val
	va.InitLen = n + 1
	*lp = n + 1
	if val.IsHeapRef() {
		h.ElementBarrier(h.ElemStoreRef(*ep), va, n)
	}
	return true
}

// appendCopies is how many values AppendElems writes one by one at the
// most: a call of the runtime's copy costs more than as many stores.
const appendCopies = 8

// AppendElems is ObjAppendElem of each of vals to oh's object, all of them
// or, where the store is not the object's own or has no room for them all,
// none. The barrier is told of the slots once.
func (h *Heap) AppendElems(oh *ObjectHeader, vals []Value) bool {
	ah := (*ArrayHeader)(unsafe.Pointer(oh))
	if ah.Elems == RefNull {
		return false
	}
	elems := h.cage.ptrAt(ah.Elems)
	va := (*ValueArrayHeader)(unsafe.Add(elems, -ValueArrayHdrSize))
	n := ah.Length
	if va.IsShared() || uint64(n)+uint64(len(vals)) > uint64(va.AllocCap) {
		return false
	}
	to := n + uint32(len(vals))
	store := h.ElemStoreRef(ah.Elems)
	at := unsafe.Add(elems, uintptr(n)*ValueSize)
	// The values, then the length that says they are there, then the barrier.
	// Each way ends by itself, so that the one without a call keeps what it
	// holds in registers.
	if len(vals) > appendCopies {
		copy(unsafe.Slice((*Value)(at), len(vals)), vals)
		va.InitLen = max(va.InitLen, to)
		ah.Length = to
		h.StoreElemRange(store, n, to)
		return true
	}
	for i, v := range vals {
		*(*Value)(unsafe.Add(at, uintptr(i)*ValueSize)) = v
	}
	va.InitLen = max(va.InitLen, to)
	ah.Length = to
	if f := va.Flags; f&FlagLogged == 0 || f&FlagCarded != 0 && f&ColorMask != ColorYoung {
		h.StoreElemRange(store, n, to)
	}
	return true
}

// ObjEnsureElemsCap ensures obj has a private (non-shared) ValueArray with
// capacity >= needCap, copying existing elements and publishing the new store.
func (h *Heap) ObjEnsureElemsCap(obj Ref, needCap uint32) (Ref, error) {
	oldStore := h.ObjElemsStore(obj)
	if oldStore != RefNull {
		va := h.ValueArrayHeader(oldStore)
		if !va.IsShared() && va.AllocCap >= needCap {
			return oldStore, nil
		}
	}
	var oldLen, oldCap uint32
	if oldStore != RefNull {
		va := h.ValueArrayHeader(oldStore)
		oldLen = va.InitLen
		oldCap = va.AllocCap
	}
	var newCap uint32
	if oldCap >= 16384 {
		newCap = oldCap + oldCap>>1 + 16
	} else {
		newCap = oldCap * 2
	}
	if newCap < 4 {
		newCap = 4
	}
	// Room to grow into is asked for only as far as a storage goes.
	newCap = max(min(newCap, h.maxElems), needCap)
	newStore, err := h.AllocValueArray(KindValueArray, newCap)
	if err != nil {
		return RefNull, err
	}
	if oldLen > 0 {
		src := unsafe.Slice((*Value)(unsafe.Add(h.cage.ptrAt(oldStore), ValueArrayHdrSize)), int(oldLen))
		dst := unsafe.Slice((*Value)(unsafe.Add(h.cage.ptrAt(newStore), ValueArrayHdrSize)), int(oldLen))
		copy(dst, src)
		h.ValueArrayHeader(newStore).InitLen = oldLen
	}
	h.ObjSetElems(obj, newStore)
	h.ObjectHeader(obj).Aux16 &^= ObjFlagSharedElems
	return newStore, nil
}

// --- Extern payload helpers ---

// ObjSetExtern makes data, of extBytes, the Go payload of obj, in place of
// the one it has, or takes that away where data is nil. A payload replaced
// keeps its slot, and so obj its place in the list of its age.
func (h *Heap) ObjSetExtern(obj Ref, data any, extBytes uint64) {
	hdr := h.Header(obj)
	slot := h.externOf(obj, hdr)
	if data == nil {
		if slot != nil {
			h.dropExtern(obj)
			if h.profiles != nil {
				h.profileShrunk(obj, 0)
			}
			h.reconcileLimit()
		}
		return
	}
	if slot == nil {
		h.AttachExtern(obj, data, extBytes)
		return
	}
	slot.Data = data
	if h.goStack.on && !h.isLiveHeader(hdr) {
		h.replacedExterns = append(h.replacedExterns, obj)
	}
	if hdr.Flags&FlagLogged == 0 {
		h.RememberOwner(obj)
	}
	h.ObjResizeExtern(obj, extBytes)
}

// --- Cell reopen helper (for generator resumption) ---

// ReopenCell re-opens a closed Cell on stackSlotRef (copying its value to the
// stack slot first is the caller's responsibility).
func (h *Heap) ReopenCell(cell Ref, stackSlotRef Ref) {
	c := h.CellHeader(cell)
	c.Aux16 |= CellOpen
	c.Aux32 = uint32(stackSlotRef)
	c.Value = Undefined
}

// --- RecordWord update helper ---

// SetRecordWordSlot writes val into slot idx of a KindRecordWord and runs the
// object barrier on rw.
func (h *Heap) SetRecordWordSlot(rw Ref, idx int, val Value) {
	*(*Value)(unsafe.Add(h.cage.ptrAt(rw), RecordWordHdrSize+uintptr(idx)*ValueSize)) = val
	if val.IsHeapRef() {
		h.ObjectBarrier(rw)
	}
}

// AllocRecordWordOf allocates a KindRecordWord with capacity slots, 1 or more,
// for the one index of mask, whose value is val.
func (h *Heap) AllocRecordWordOf(mask uint64, val Value, capSlots int) (Ref, error) {
	ref, err := h.AllocRecordWordCap(mask, capSlots)
	if err == nil {
		// No barrier: the record is young.
		h.RecordWordHeader(ref).Vals()[0] = val
	}
	return ref, err
}

// AllocRecordWordCap allocates a KindRecordWord with capacity slots initialized
// to Undefined (Aux16 = capacity, Aux32 = live count if caller tracks it).
func (h *Heap) AllocRecordWordCap(mask uint64, capSlots int) (Ref, error) {
	sz := alignUp64(uint64(RecordWordHdrSize)+uint64(capSlots)*ValueSize, 8)
	ref, err := h.AllocDynamic(sz, KindRecordWord)
	if err != nil {
		return RefNull, err
	}
	ptr := h.cage.ptrAt(ref)
	rw := (*RecordWordObj)(ptr)
	rw.Aux16 = uint16(capSlots)
	rw.Mask = mask
	for i := 0; i < capSlots; i++ {
		*(*Value)(unsafe.Add(ptr, RecordWordHdrSize+uintptr(i)*ValueSize)) = Undefined
	}
	return ref, nil
}
