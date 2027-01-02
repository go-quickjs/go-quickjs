package heap

import (
	"cmp"
	"math"
	"slices"
	"sync/atomic"
	"time"
)

// A runtime collects as its script runs, and none does while its host leaves it
// alone: what the script let go of last, and the memory kept for what it was to
// allocate next, would stay for as long as nobody calls it. So the VM has a heap
// collected that is left alone for some seconds (package vm's idle.go), by
// CollectIdle, where that is worth it.
const (
	// idleLeast is what a heap is to have allocated since memory was last given
	// back (CollectAll) for CollectIdle to be worth it, or an eighth of what is
	// in use, if that is more.
	idleLeast = 1 << 20
	// idleBehind is how much may have been allocated while CollectIdle's mark was
	// open: what died of it the mark has kept.
	idleBehind = 64 << 10
)

// SinceGivenBack is what the heap has allocated since memory was last given back
// (CollectAll, CollectIdle, Polled), and what it has come to keep on Go's heap
// since, if that is more than it was.
func (h *Heap) SinceGivenBack() uint64 {
	onGo := h.onGo()
	return h.TotalAllocatedBytes() - h.givenBack.made + onGo - min(onGo, h.givenBack.onGo)
}

// IdleWorth reports whether CollectIdle is worth it: also where the host has dropped
// values, each of which may have kept most of what is in use, where a cycle of Go's has
// passed the heap by (AfterGoCycle), and where much that has died is named on Go's heap
// still (HeldStill).
func (h *Heap) IdleWorth() bool {
	return !h.closed && !h.ended && (h.SinceGivenBack() >= max(idleLeast, h.inUse()/8) || h.passedBy || h.lateRecords.held >= idleLeast || h.DroppedWaits() && h.inUse() >= idleLeast)
}

// noteMade is where what has been allocated is counted: the pace of Go's collector is
// told (gopace's Made), and past idleAt the heap wants to be collected once its runtime is
// left alone.
func (h *Heap) noteMade() {
	h.goPace.Made(h.totalAllocated)
	if h.totalAllocated >= h.idleAt {
		h.idleAt = math.MaxUint64
		h.idleWanted = true
	}
}

// IdleWanted reports, once, as the first call since the heap was made or IdleOver
// ends, that its runtime is to be looked at, and once more where the heap has
// allocated enough for CollectIdle to be worth it soon (IdleSoon).
func (h *Heap) IdleWanted() bool {
	w := h.idleWanted
	h.idleWanted = false
	return w
}

// WantIdle has IdleWanted report now, whatever was allocated.
func (h *Heap) WantIdle() { h.idleWanted = true }

// IdleSoon reports whether the heap has allocated enough for that, was passed by, or has
// as much named still that has died.
func (h *Heap) IdleSoon() bool {
	return h.passedBy || h.SinceGivenBack() >= idleLeast || h.lateRecords.held >= idleLeast
}

// CalledSince reports whether a call of the host's has begun since it was last
// asked.
func (h *Heap) CalledSince() bool {
	c := h.called
	h.called = false
	return c
}

// IdleOver has IdleWanted report the next times.
func (h *Heap) IdleOver() {
	h.idleWanted = true
	h.idleAt = h.TotalAllocatedBytes() + idleLeast
	if since := h.SinceGivenBack(); since < idleLeast {
		h.idleAt -= since
	}
}

// CollectIdle is CollectAll a step at a time, each of about most, for who can give
// way between two: it reports whether there is more to do, for which it is to be
// called again. It marks in steps where scripts' own collections do not, for what a
// call of the host's waits for is a step, and at a stroke where the heap is too small
// for a step to be shorter. GiveFree is to follow its end.
//
// The runtime may run between two calls. The mark goes on by the script's own
// safepoints then, and whichever call finds it ended after much was allocated has
// another opened. So has the call that ends a mark which a script had opened: what
// the script let go of after that, the mark has kept.
func (h *Heap) CollectIdle(most time.Duration) (more bool) {
	if h.closed || h.ended || h.noGC != 0 {
		return false
	}
	h.goStack.enter()
	h.SweepDroppedHostRoots()
	m := &h.steps
	start, open := h.stepNow(), m.on
	m.idle = true
	defer func() { m.idle = false }()
	if !h.openedFor(true) {
		h.CollectAll()
		return false
	}
	if open {
		// The script may have run since the last step.
		m.hold = true
		h.collectMinor()
		m.hold = false
	}
	m.taken = m.taken || open && !m.byIdle
	m.byIdle = true
	behind, taken := m.alloc, m.taken
	if h.stepOn(most - (h.stepNow() - start)) {
		h.lastStep()
		return behind > idleBehind || taken
	}
	m.ended = h.stepNow()
	m.took = m.ended - start
	return true
}

// The first restHeaps heaps of a process that are collected so keep a nursery's blocks,
// and restStack of the value stack: the first call after a rest found them gone, and
// took half as long again for the 150 page faults. Where many are at rest that is worth
// more as memory.
const (
	restHeaps = 4
	restStack = 64 << 10
)

// resting is how many heaps keep that.
var resting atomic.Int32

// keepsWarm reports whether h is one of the heaps that keep some memory while they are
// at rest.
func (h *Heap) keepsWarm() bool {
	if hooks := h.cage.hooks; hooks != nil && hooks.KeepsWarm != nil {
		return hooks.KeepsWarm()
	}
	s := h.cage.owner.set
	if s.rests.Load() {
		return true
	}
	if resting.Add(1) > restHeaps {
		resting.Add(-1)
		return false
	}
	s.rests.Store(true)
	return true
}

// restsNoMore has the heap of s no more among those that keep that: another may.
func (s *mappingSet) restsNoMore() {
	if s.rests.Swap(false) {
		resting.Add(-1)
	}
}

// GiveFree gives the system the pages of the free blocks beside those in use, of
// chunks that no collection gives back whole, and what a deep call has touched of the
// value stack. A heap left with 100 KB alive had kept 5.9 MB of blocks. The memory
// stays the heap's: its next use has the system find pages for it again.
func (h *Heap) GiveFree() {
	if goMemory || h.closed || h.ended || h.poisons() {
		return
	}
	h.lookAgain() // no collection comes just before where a call of the host's ended the mark
	c := h.cage
	blocks, stack := 0, uint64(0) // that it keeps
	if !c.spent && !h.nearLimit && h.keepsWarm() {
		blocks, stack = int(h.cfg.MinorTrigger/BlockSize), restStack
	}
	// The last of the free blocks are the next to be taken.
	free := slices.Clone(h.freeBlocks[:max(len(h.freeBlocks)-blocks, 0)])
	slices.SortFunc(free, func(a, b *blockMeta) int { return cmp.Compare(a.baseAddr, b.baseAddr) })
	for len(free) != 0 {
		n := 1 // a run of them, side by side in their chunk
		for n < len(free) && free[n].chunk == free[0].chunk && free[n].baseAddr == free[0].baseAddr+uintptr(n)*BlockSize {
			n++
		}
		run, ch := free[:n], free[0].chunk
		free = free[n:]
		at := uint64(run[0].baseAddr - ch.base)
		from, to := alignUp64(at, osPageSize), (at+uint64(n)*BlockSize)&^(osPageSize-1)
		if from >= to || c.hooks.discard(ch.mem()[from:to]) != nil {
			continue
		}
		for _, blk := range run {
			if at := uint64(blk.baseAddr - ch.base); !blk.given && at >= from && at+BlockSize <= to {
				blk.given = true
				c.givenBlocks++
			}
		}
	}
	for _, s := range h.stacks {
		if from := alignUp64(max(uint64(s.highWater)*ValueSize, stack), osPageSize); from < s.commBytes {
			_ = c.hooks.discard(s.mem[from:s.commBytes])
		}
	}
	h.tellHeld()
}

// takeGiven is where a free block is taken: its pages are the system's no longer.
func (c *cage) takeGiven(blk *blockMeta) {
	if blk.given {
		blk.given = false
		c.givenBlocks--
	}
}

// noneGiven is where the whole of ch is given back.
func (c *cage) noneGiven(ch *cageChunk) {
	if c.givenBlocks != 0 {
		for _, blk := range ch.blocks {
			c.takeGiven(blk)
		}
	}
}
