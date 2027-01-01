package heap

import "unsafe"

// RememberOwner records an old engine-heap object in the remembered set.
// It is strictly non-collecting so it is safe to call from native stubs and
// bounded critical sections.
func (h *Heap) RememberOwner(owner Ref) {
	if owner == RefNull {
		return
	}
	hdr := h.Header(owner)
	if hdr.Flags&FlagLogged != 0 {
		return
	}
	hdr.Flags |= FlagLogged
	if len(h.remSet) < cap(h.remSet) {
		h.remSet = append(h.remSet, owner)
		return
	}
	if h.mistold != nil {
		// A test's planted fault (MisTell), which leaves the list no room so
		// that each call comes here.
		hdr.Flags &^= FlagLogged
		if owner = h.mistold(owner); owner != RefNull && h.Header(owner).Flags&FlagLogged == 0 {
			h.Header(owner).Flags |= FlagLogged
			h.remSet = append(h.remSet, owner)[: len(h.remSet)+1 : len(h.remSet)+1]
		}
		return
	}
	newCap := cap(h.remSet) * 2
	if newCap < 256 {
		newCap = 256
	}
	next := make([]Ref, len(h.remSet), newCap)
	copy(next, h.remSet)
	h.remSet = append(next, owner)
}

// MisTell plants a fault, for a test of the check that is to find it
// (Checks' Remembered): until the next collection each owner a barrier of an
// old object tells of, native code's too, is replaced by what f says, or
// forgotten where that is 0; and no record is touched (TouchRecord).
func (h *Heap) MisTell(f func(owner Ref) Ref) {
	h.mistold = f
	h.remSet = h.remSet[:len(h.remSet):len(h.remSet)]
}

// ObjectBarrier runs the generational write barrier on owner after storing a
// reference into one of owner's fixed slots, PropStore slots, or Go payload.
func (h *Heap) ObjectBarrier(owner Ref) {
	if owner == RefNull {
		return
	}
	if h.Header(owner).Flags&FlagLogged == 0 {
		h.RememberOwner(owner)
	}
}

// StoreRef writes ref into refPtr belonging to owner and runs the object barrier.
func (h *Heap) StoreRef(owner Ref, refPtr *Ref, ref Ref) {
	*refPtr = ref
	if ref != RefNull {
		h.ObjectBarrier(owner)
	}
}

// StoreElem writes val into slot idx of a ValueArray or EphemeronTable and runs
// the element barrier. For a carded old store, it
// always marks the card for idx even when FlagLogged is already set.
func (h *Heap) StoreElem(store Ref, idx uint32, val Value) {
	hdr := h.ValueArrayHeader(store)
	slotPtr := h.ValueArraySlotPtr(store, idx)
	*slotPtr = val
	if val.IsHeapRef() {
		h.ElementBarrier(store, hdr, idx)
	}
}

// ElementBarrierRef runs the carded/uncarded element barrier for slot idx of store.
func (h *Heap) ElementBarrierRef(store Ref, idx uint32) {
	if store == RefNull {
		return
	}
	h.ElementBarrier(store, h.ValueArrayHeader(store), idx)
}

// ElementBarrier runs the carded/uncarded element barrier for slot idx of store.
func (h *Heap) ElementBarrier(store Ref, hdr *ValueArrayHeader, idx uint32) {
	f := hdr.Flags
	if f&FlagCarded != 0 {
		if f&ColorMask == ColorYoung {
			return
		}
		h.markCard(store, hdr.AllocCap, idx)
		if f&FlagLogged == 0 {
			h.RememberOwner(store)
		}
		return
	}
	if f&FlagLogged == 0 {
		h.RememberOwner(store)
	}
}

// StoreElemRange runs the range element barrier for a bulk write to slots
// [startIdx, endIdx) of a ValueArray or EphemeronTable.
func (h *Heap) StoreElemRange(store Ref, startIdx, endIdx uint32) {
	if endIdx <= startIdx {
		return
	}
	hdr := h.ValueArrayHeader(store)
	f := hdr.Flags
	if f&FlagCarded != 0 {
		if f&ColorMask == ColorYoung {
			return
		}
		firstCard := startIdx >> CardShift
		lastCard := (endIdx - 1) >> CardShift
		cards := h.cardBytes(store, hdr.AllocCap)
		for k := firstCard; k <= lastCard; k++ {
			cards[k>>3] |= 1 << (k & 7)
		}
		if f&FlagLogged == 0 {
			h.RememberOwner(store)
		}
		return
	}
	if f&FlagLogged == 0 {
		h.RememberOwner(store)
	}
}

func (h *Heap) markCard(store Ref, allocCap, idx uint32) {
	k := idx >> CardShift
	cards := h.cardBytes(store, allocCap)
	cards[k>>3] |= 1 << (k & 7)
}

func (h *Heap) cardBytes(store Ref, allocCap uint32) []byte {
	n := (uint64(allocCap) + 511) / 512
	p := unsafe.Add(h.cage.ptrAt(store), uintptr(ValueArrayHdrSize)+uintptr(allocCap)*ValueSize)
	return unsafe.Slice((*byte)(p), n)
}

func (h *Heap) clearCards(store Ref, allocCap uint32) {
	clear(h.cardBytes(store, allocCap))
}
