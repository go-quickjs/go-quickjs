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
