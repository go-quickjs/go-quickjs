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
			if t := h.spans.starts[ref>>startsShift]; t != nil && t[ref&(1<<startsShift-1)>>6]&(1<<(ref&63)) != 0 {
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
func (h *Heap) noteDied(was, last uint64) {
	if was < last+h.cfg.MajorMinBytes {
		return
	}
	grown, now := was-last, h.inUse()
	if now >= was {
		h.keptOf = 1
		return
	}
	died := min(was-now, grown)
	h.keptOf = float32(min(1, float64(grown-died)/float64(died)))
}

// smallGrowth is how much a heap may grow between two major collections however
// much of it is on Go's heap.
const smallGrowth = 64 << 20

// nextMajor is the bytes in use at which a major collection is due: once there
// is as much garbage as the last one left in use, going by how much of what
// came before that one it found dead (keptOf), and at three times what it left
// at the latest. A program that loads keeps most of what it makes: at twice
// what each left, those of Web Tooling's tools found a sixth to a third dead
// and marked all the rest again.
//
// What of it is on Go's heap, records and payloads, has room to grow from Go's
// collector too, which lets the dead there and the living come to twice what
// lives: counted in full here, it had that room twice, and the lines of a heap
// half of which is records grew to three times what lived in them. So the growth
// is by what the heap has of its own, but by half of what all of it would give at
// the least: a collection marks what the records hold as well, and a heap of
// hardly anything else would else have one for each few megabytes. A small heap
// (smallGrowth) grows as if all of it were its own: what that lets Go's heap
// keep is little beside the process, and its collections come the more often.
//
// Twice what the last one left would, of a heap whose gaps are filled, be twice its
// lines, on which new objects could each keep a line again: there it is due
// once the heap has grown, past its gaps, by as much as is alive. Where the
// process is near the limit the host has set for Go's memory, it is due once
// the heap has grown by a quarter, if as long has passed since the last as that
// one took: a runtime that lives near the limit spends half its time in them at
// most, and past twice its size, as ever, what its garbage costs.
func (h *Heap) nextMajor() uint64 {
	last := h.lastInUse()
	all := h.untilAsMuchDied(last)
	grows := max(h.untilAsMuchDied(last-min(last, h.lastMajorOfGos)), all/2, min(all, smallGrowth))
	due := max(last+grows, h.cfg.MajorMinBytes)
	if h.gapped {
		due = last + max(h.lastMajorLiveBytes, h.cfg.MajorMinBytes)
	}
	if h.nearLimit && time.Since(h.majorEnd) >= h.majorTook {
		due = min(due, last+max(last/4, h.cfg.MinorTrigger))
	}
	return due
}
