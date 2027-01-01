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

// goGrowth is how much a heap may grow by between two major collections with what
// it keeps on Go's heap, records and payloads, counted in full. That is what a
// collection costs by: it marks what the records hold and walks the records
// themselves. But Go's collector gives them room to grow too, up to twice what lives,
// and past this size the heap grows by what it has of its own, or by half of what all of
// it would give, if that is more.
//
// Not so with the JIT (Config.CountGos). In Web Tooling's 18 tools the heap itself is
// alike in both modes, and has up to 76 MB more in use with all of it counted, 28 with
// the JIT. What differs is Go's heap, 330 MB at the most and 555 with compiled code and
// feedback on it. Without the JIT the process's peak follows the engine's heap, and
// rose by those 76 MB, a tenth; with it the peak is Go's heap's, and rose by a
// hundredth, for a fiftieth of the time.
const goGrowth = 96 << 20

// nextMajor is the bytes in use at which a major collection is due: once there
// is as much garbage as the last one left in use, going by how much of what
// came before that one it found dead (keptOf), and at three times what it left
// at the latest. A program that loads keeps most of what it makes: at twice
// what each left, those of Web Tooling's tools found a sixth to a third dead
// and marked all the rest again.
//
// What of it is on Go's heap, records and payloads, counts in full up to goGrowth,
// and past that only where Config.CountGos is set.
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
	grows := h.untilAsMuchDied(last)
	if !h.cfg.CountGos {
		grows = max(h.untilAsMuchDied(last-min(last, h.lastMajorOfGos)), grows/2, min(grows, goGrowth))
	}
	due := max(last+grows, h.cfg.MajorMinBytes)
	if h.gapped {
		due = last + max(h.lastMajorLiveBytes, h.cfg.MajorMinBytes)
	}
	if h.nearLimit && time.Since(h.majorEnd) >= h.majorTook {
		due = min(due, last+max(last/4, h.cfg.MinorTrigger))
	}
	return due
}

// noteLeft notes after a major collection what is in use, by which the next ones
// are due, but for behind of it, which is thought to be dead and kept
// (diedBehind). All that sets those sizes goes through here. An estimate that is
// more than what there is would have them wrap round, and no major collection be
// made any more: a heap that is checked panics for that, and for a due size that
// no rule of nextMajor's comes to.
func (h *Heap) noteLeft(behind uint64) {
	inUse := h.inUse()
	if behind > inUse && h.poisons() {
		panic(fmt.Sprintf("heap: %d bytes are thought to have died behind a mark that left %d in use", behind, inUse))
	}
	h.lastMajorInUse = inUse - min(behind, inUse)
	h.lastMajorRecords = h.recordBytes
	h.lastMajorOnGo = h.onGo()
	h.lastMajorOfGos = h.externs.goBytes + h.recordBytes
	if h.poisons() {
		if due, most := h.nextMajor(), 4*h.lastInUse()+h.lastMajorLiveBytes+h.cfg.MajorMinBytes; due > most {
			panic(fmt.Sprintf("heap: the next major collection is due at %d bytes in use, with %d now: %d at most", due, inUse, most))
		}
	}
}
