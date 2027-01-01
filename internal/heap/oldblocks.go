package heap

// What a minor collection asks of a reference is first whether what it names was
// there at the last collection: then it is neither marked nor freed. Its color
// says so, which is a line of memory that the caches mostly do not have, for each
// of the thousands of references that the runtime's tables hold and that have
// not changed since. Its block says it as well: every young object lies in one
// that was taken to allocate in since (takeBlock), a few of the heap's, or is a
// large one. So what goes by all that a table holds costs a few instructions for
// each reference of it, and touches no object.

// takeBlock notes that blk is allocated in from now on.
func (h *Heap) takeBlock(blk *blockMeta) {
	if blk.usedSinceGC {
		return
	}
	blk.usedSinceGC = true
	h.usedSinceGCBlocks = append(h.usedSinceGCBlocks, blk)
	if is64Bit == 1 {
		b := h.cage.blockOf(blk.baseAddr - h.cage.baseAddr)
		if b >= uintptr(len(h.taken)) {
			h.taken = append(h.taken, make([]bool, b+1-uintptr(len(h.taken)))...)
		}
		h.taken[b] = true
	}
}

// leaveBlock takes takeBlock back, at a collection.
func (h *Heap) leaveBlock(blk *blockMeta) {
	blk.usedSinceGC = false
	if is64Bit == 1 {
		h.taken[h.cage.blockOf(blk.baseAddr-h.cage.baseAddr)] = false
	}
}

// inOldBlock reports whether ref is in a block that nothing has been allocated
// in since the last collection: what it names is not young. On 32-bit systems,
// where the blocks lie anywhere, and of a large object it says no.
func (h *Heap) inOldBlock(ref Ref) bool {
	b := uintptr(ref-h.cage.firstRef) >> (15 - refShift) // blockOf
	return is64Bit == 1 && b < uintptr(len(h.taken)) && !h.taken[b]
}

// isLiveMinor is IsLive as a minor collection has it for a reference that a
// table held at the last collection or was given since.
func (h *Heap) isLiveMinor(ref Ref) bool {
	if h.inOldBlock(ref) {
		if h.poisons() && ref != RefNull {
			h.checkOld(ref)
		}
		return ref != RefNull
	}
	return h.IsLive(ref)
}

// checkOld fails where what ref names, in a block that inOldBlock says has
// nothing young, is not alive.
func (h *Heap) checkOld(ref Ref) {
	if err := h.CheckRef(ref); err != nil {
		panic(err)
	}
	if !h.IsLive(ref) {
		panic("heap: a minor collection meets a reference to an object that the last collection found dead")
	}
}
