package heap

// The last step of a mark in steps finds dead at once what a program let go of
// since the mark before, and gave each large object and chunk of it back to the
// system by a call of its own: up to 160 of them, more than a millisecond of the
// longest pauses. So it gives nothing back. The memory stays committed, as warm
// memory does, and is allocated from as that is; and the minor collections that
// follow give back what is more than is to be kept, some of it each, where
// neighbours have become one piece.

// lateBack is what the heap keeps committed once that is done.
type lateBack struct {
	on     bool
	large  uint64 // bytes of dead large objects (warmLOS)
	blocks int    // empty blocks
}

// lateBytes is how much a minor collection gives back of it.
const lateBytes = 8 << 20

// givesBackLate reports whether the last step may leave what it finds dead
// committed: not where memory is short, or the heap is to be made small, or where
// what is dead is to fault.
func (h *Heap) givesBackLate() bool {
	return is64Bit == 1 && !h.poisons() && !h.nearLimit && !h.givingBack && !h.cage.spent && !h.steps.idle && h.cage.fences == nil
}

// givesBackAside reports whether a major collection at a stroke may leave that to another
// goroutine (trimAside). It does not leave it to the minor collections, as the last step
// does: one is made as a turn ends, for a host that may not call again (TurnEnded).
func (h *Heap) givesBackAside() bool { return h.givesBackLate() && h.cage.hooks == nil }

// giveBackLate is a minor collection's part of that, once its blocks are swept, and
// reports whether it gave back any blocks, which are on the list of the free ones
// still.
func (h *Heap) giveBackLate() bool {
	left := uint64(lateBytes)
	if !h.givesBackLate() {
		left = 1 << 62
	}
	left -= h.cage.trimWarmBy(h.late.large, left)
	free, gave := len(h.freeBlocks), false
	// An allocation takes the list's last.
	for _, blk := range h.freeBlocks {
		ch := blk.chunk
		if free <= h.late.blocks || left < ChunkSize {
			break
		}
		if ch != h.openChunk && ch.committed && ch.usedBlks == 0 && h.cage.decommitChunk(ch) {
			free, left, gave = free-len(ch.blocks), left-ChunkSize, true
		}
	}
	h.late.on = left < ChunkSize // or there is no more
	return gave
}

// The dead records of a last step are found at once too, and what names them in
// Go's memory is the runtime's to go through: a million layouts that die together
// are a million transitions out of the layouts they grew from. The runtime leaves
// that to the minor collections as well, where it may (LetsGoLate), and Go's pace is
// told of the bytes once nothing names them: a cycle asked for before marks them.
type lateRecords struct {
	stroke bool   // a major collection at a stroke is under way
	held   uint64 // bytes that RecordFreed took back and Go's memory names still
	added  uint64 // of those, what the collection under way added
	free   uint64 // what nothing names any more, not told yet
}

// LetsGoLate reports, as a collection goes through the runtime's weak tables,
// whether it may leave some of what it goes through to the next: not a major one at a
// stroke, which stands still for its marking already and may be a turn's last, nor
// where memory is short, or the heap is to be made small.
func (h *Heap) LetsGoLate() bool {
	return !h.lateRecords.stroke && !h.nearLimit && !h.givingBack && !h.cage.spent && !h.steps.idle
}

// HeldStill tells that n of the bytes this collection has freed on Go's heap are
// named there until HeldNoMore. A runtime that is left alone then is collected as one
// that has allocated much is (IdleSoon, IdleWorth): no collection of a script's comes.
func (h *Heap) HeldStill(n uint64) {
	h.lateRecords.held += n
	h.lateRecords.added += n
	h.idleWanted = true // once this call is over
}

// HeldNoMore tells that nothing names what HeldStill said.
func (h *Heap) HeldNoMore() {
	h.lateRecords.free += h.lateRecords.held
	h.lateRecords.held = 0
}

// tellLate tells Go's pace of what nothing names any more since the last collection.
func (h *Heap) tellLate() {
	if n := h.lateRecords.free; n != 0 {
		h.lateRecords.free = 0
		h.tellGo(n)
	}
}
