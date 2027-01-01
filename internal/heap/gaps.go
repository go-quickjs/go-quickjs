package heap

import (
	"fmt"
	"math/bits"
	"time"
)

// A line stays while one object on it lives, and no object is moved. Where a
// script keeps one small object of many it makes, each keeps a line, and the
// heap grows to several times what is alive in it. A major collection that
// leaves the heap so has the blocks filled between their objects, not only
// where whole lines are free: until the next one, a block that is allocated
// from is given holes from the end of one object to the beginning of the next
// (gapsOf).
//
// What lies in a gap is an object as any other, young beside old ones. No
// mark is a line's alone: a line stays marked, through the minor collections,
// for the old objects on it, whether the young ones live or die, and what
// died in a gap is found by the block's gaps being looked for again, which a
// minor collection has done for each block that was allocated from. The bytes
// in use count lines, and do not grow by what fills one.

const (
	// gapMin is the least gap that is filled, and the largest object that is
	// allocated in gaps: a larger one, which would pass by most of them, goes
	// to the overflow block.
	gapMin = 64
	// gapLooks is how many blocks without a gap an allocation looks at before
	// it takes a free one, and leaves the others to those after it: a large
	// part of the heap may be dense, and finding that takes some microseconds
	// a block.
	gapLooks = 16
	// gapMinInUse is the least the blocks' marked lines take for their gaps to
	// be filled.
	gapMinInUse = 8 << 20
)

// gapsWanted reports whether the blocks are to be filled in their gaps, where
// a major collection has left live bytes in lines of inUse bytes: what lies
// between the objects is more than they are. A heap that does not note where
// its objects begin (goStack) cannot know the gaps.
func (h *Heap) gapsWanted(live, inUse uint64) bool {
	return h.goStack.on && (inUse >= gapMinInUse && inUse > 2*live || h.cfg.Gaps)
}

// fillGaps has every block that is in use allocated from.
func (h *Heap) fillGaps() {
	h.stats.GapMajors++
	h.recyclableBlocks = append(h.recyclableBlocks, h.fullBlocks...)
	clear(h.fullBlocks)
	h.fullBlocks = h.fullBlocks[:0]
}

// holesOf are the holes of blk, a recyclable block, to allocate in.
func (h *Heap) holesOf(blk *blockMeta) []hole {
	if h.gapped {
		return h.gapsOf(blk)
	}
	return blk.holes
}

// gapsOf are the holes of blk between its objects. Those are the ones that
// the marks since the last major collection met: nothing has been allocated
// in blk since the last collection, which took what had been before into its
// marks, or left it dead.
func (h *Heap) gapsOf(blk *blockMeta) []hole {
	blk.state = blockRecyclable
	from := placeOf(h.cage.refOf(blk.baseAddr))
	at, starts := h.cage.blockOf(from)*blockStarts, h.goStack.starts
	if at >= uintptr(len(starts)) || uintptr(len(starts))-at < blockStarts {
		return blk.holes // the marks have not come to it
	}
	gaps := h.gaps[:0]
	end := blk.baseAddr + BlockHeaderSize
	for i, w := range starts[at : at+blockStarts] {
		for ; w != 0; w &= w - 1 {
			ref := refAt(from + uintptr(i<<6+bits.TrailingZeros64(w))<<3)
			obj := h.cage.addrOf(ref)
			if obj-end >= gapMin {
				gaps = append(gaps, hole{end, obj})
			}
			end = obj + uintptr(h.AllocSize(ref))
		}
	}
	if last := blk.baseAddr + BlockSize; last-end >= gapMin {
		gaps = append(gaps, hole{end, last})
	}
	h.gaps = gaps
	if h.cfg.Gaps && len(gaps) != 0 {
		Ran.Gaps.Add(1)
	}
	h.checkGaps(gaps)
	return gaps
}

// checkGaps fails, in a heap that knows its objects one by one, where one of
// them that has not been found dead lies in a gap.
func (h *Heap) checkGaps(gaps []hole) {
	if !h.spans.whole {
		return
	}
	h.settleSpans()
	for _, g := range gaps {
		for at := g.start; at < g.end; at += 8 {
			ref := h.cage.refOf(at)
			if h.spans.starts.has(ref) {
				panic(fmt.Sprintf("heap: the gap %#x..%#x of a block has the object %#x in it", h.cage.refOf(g.start), h.cage.refOf(g.end), ref))
			}
		}
	}
}

// untilAsMuchDied is how much a heap grows by until n bytes of it are dead, if
// as much of it dies as before the last major collection: n where all does, and
// 2n at the most, where less than half did.
func (h *Heap) untilAsMuchDied(n uint64) uint64 {
	return n + min(n, uint64(float64(n)*float64(h.keptOf)))
}

// noteDied sets keptOf after a major collection, before which was bytes were in
// use, had the heap grown since the one before it by more than the least that
// makes one due: what little a host's own call finds says nothing.
func (h *Heap) noteDied(was, last, now uint64) {
	if was < last+h.cfg.MajorMinBytes {
		return
	}
	grown := was - last
	if now >= was {
		h.keptOf = 1
		return
	}
	died := min(was-now, grown)
	h.keptOf = float32(min(1, float64(grown-died)/float64(died)))
}

// majorGrowth is how many times what the last major collection left the heap grows by
// before the next, what it has on Go's heap counted twice (dueAt). More is fewer marks
// and a higher peak.
const majorGrowth = 2

// ownBytes is what the heap has in its own lines and large objects, as its last
// collection left them, with the large ones made since.
func (h *Heap) ownBytes() uint64 { return h.occupiedLineBytes + h.largeObjectBytes }

// grownDue reports whether the heap has grown enough for a major collection. young is
// what was allocated in the lines since the last collection and is likely to live,
// where that is asked before the minor one.
func (h *Heap) grownDue(young uint64) bool { return h.dueAt(h.ownBytes()+young, h.onGo()) }

// dueAt reports whether a major collection is due with own bytes in the heap's lines and
// large objects, and onGo on Go's heap. There is this one rule, for what died here and
// for what the dead keep on Go's heap alike. It is due
//
//   - once the heap's own memory has grown by as much as has as much garbage in it as
//     the last one left in use, going by how much of what came before that one it found
//     dead (untilAsMuchDied). Twice what it left would, of a heap whose gaps are filled,
//     be twice its lines, on which new objects could each keep a line again: there it is
//     once the heap has grown, past its gaps, by as much as is alive.
//   - or once both have grown by majorGrowth times what the last one left of them, what
//     is on Go's heap counted twice: all of it is alive to Go's collector, the part that
//     has died here too, and it lets its heap grow by as much again. Of the heap's own
//     memory no more counts as left than twice what was alive, so that a heap of many
//     holes does not wait for longer.
//
// In either case it has grown by MajorMinBytes at the least, each byte counted once
// whichever heap it is on. A minor collection is due by bytes of Go's heap counted
// twice, so that the same count here had every one of a script that makes layouts, or
// functions of a text, be a major one.
//
// Where the process is near the limit the host has set for Go's memory, it is due once
// the heap has grown by a quarter, if as long has passed since the last as that one
// took: a runtime that lives near the limit spends half its time in them at most, and
// else what its garbage costs.
func (h *Heap) dueAt(own, onGo uint64) bool {
	held := h.hostRoots.held
	hadOwn, hadOnGo := h.lastMajorOwn+held.bytes-min(held.bytes, held.records), h.lastMajorOnGo+held.records
	grewOwn, grewOnGo := own-min(own, hadOwn), onGo-min(onGo, hadOnGo)
	least := h.untilAsMuchDied(hadOwn)
	if h.gapped {
		least = h.lastMajorLiveBytes
	}
	if grewOwn >= max(least, h.cfg.MajorMinBytes) {
		return true
	}
	if grewOwn+grewOnGo >= h.cfg.MajorMinBytes && grewOwn+2*grewOnGo >= majorGrowth*(min(hadOwn, 2*h.lastMajorLiveBytes)+2*hadOnGo) {
		return true
	}
	had := hadOwn + hadOnGo
	return h.nearLimit && own+onGo >= had+max(had/4, h.cfg.MinorTrigger) && time.Since(h.majorEnd) >= h.majorTook
}

// noteLeft notes after a major collection what is in use, by which the next ones
// are due, but for behind of it, which is thought to be dead and kept
// (diedBehind), as large a part of what is on either heap. All that sets those sizes
// goes through here. An estimate that is more than what there is would have them wrap
// round, and no major collection be made any more: a heap that is checked panics for it.
func (h *Heap) noteLeft(behind uint64) {
	inUse := h.inUse()
	if behind > inUse && h.poisons() {
		panic(fmt.Sprintf("heap: %d bytes are thought to have died behind a mark that left %d in use", behind, inUse))
	}
	h.lastMajorInUse = inUse - min(behind, inUse)
	left := func(n uint64) uint64 { return n }
	if part := float64(h.lastMajorInUse) / float64(max(inUse, 1)); behind != 0 {
		left = func(n uint64) uint64 { return min(n, uint64(float64(n)*part)) }
	}
	h.lastMajorOwn, h.lastMajorOnGo = left(h.ownBytes()), left(h.onGo())
}
