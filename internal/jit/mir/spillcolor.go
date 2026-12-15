package mir

import (
	"math"
	"math/bits"
	"sort"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// colorSpills gives spill slots, slots of them numbered as assigned, to
// the values spilled (spilled, general and float) so that two values share
// a slot only where they are never live at once, and returns how many
// slots are left. Each slot's row is the positions its values are live
// at, 128 buckets in two words, each bucket count's positions a power of
// two: a value used only in its block its interval, one used across
// blocks from its definition and to each use in another block and every
// block it is live through. A bucket is rounded outwards, which can only
// keep two slots apart. A slot takes the first colour of the last 24 whose
// row it does not meet, of its class, else a colour of its own.
func (c *core) colorSpills(slots int, spilled [2][]*interval, rec []useRec, xuses []xuse, live blockSets, start, end []int, count int) int {
	if slots < 2 {
		return slots
	}
	shift := max(0, bits.Len(uint(count-1))-7)
	setRange := func(occ []uint64, s, a, b int) {
		lo, hi := a>>shift, b>>shift
		if lo < 64 {
			h := min(hi, 63)
			occ[2*s] |= (^uint64(0) << lo) & (^uint64(0) >> (63 - h))
		}
		if hi >= 64 {
			l := max(lo-64, 0)
			h := min(hi-64, 63)
			occ[2*s+1] |= (^uint64(0) << l) & (^uint64(0) >> (63 - h))
		}
	}
	c.steps += len(spilled[0]) + len(spilled[1])
	occupied := c.words(2 * slots)
	floating := c.bools(slots)
	// Persistent live sets are used for large functions. Bound their
	// colouring by the intervals already found for the scan. A slot
	// retains the holes between its successive intervals.
	//
	// across marks the spilled values the dense rows number, met in the
	// walk of the spills below, each's slot by its number (slotOf), and
	// span is the first start and the last end of their intervals: no
	// block outside it has one of them live through it.
	var across valueSet
	var slotOf []int32
	spanLo, spanHi := math.MaxInt, -1
	if live.words != 0 {
		across, slotOf = c.words(live.words), c.int32s(len(live.ids))
	}
	for class, members := range spilled {
		for _, it := range members {
			v := it.v
			s := c.locs[v.ID].spill
			floating[s] = class != 0
			r := &rec[v.ID]
			if r.xhead == 0 {
				setRange(occupied, s, int(r.start), int(r.end))
			} else if across != nil {
				last := min(end[v.Block.ID], int(r.end))
				if live.has(v.Block.ID, v.ID, true) {
					last = end[v.Block.ID]
				}
				setRange(occupied, s, int(r.start), last)
				k := live.index[v.ID] - 1
				across.add(int(k))
				slotOf[k] = int32(s)
				spanLo, spanHi = min(spanLo, it.start), max(spanHi, it.end)
				for h := r.xhead; h != 0; {
					c.steps++
					u := xuses[h-1]
					setRange(occupied, s, start[u.bid], int(u.at))
					h = u.next
				}
			} else {
				setRange(occupied, s, it.start, it.end)
			}
		}
	}
	if spanHi >= 0 {
		// The blocks laid out from the first ending at the span's start
		// to the last starting at its end, their positions rising along
		// the layout. A value is live through runs of blocks one after
		// another, each run the positions from its first block's start to
		// its last's end, marked at once as the run ends -- the buckets
		// its blocks' own would set. runFrom is, by number in across, the
		// start of a value's run; was, the values of across live through
		// the block before.
		order := c.order
		i0 := sort.Search(len(order), func(i int) bool { return end[order[i].ID] >= spanLo })
		i1 := sort.Search(len(order), func(i int) bool { return start[order[i].ID] > spanHi })
		runFrom, was := c.int32s(len(live.ids)), c.words(live.words)
		prevEnd := 0
		for _, b := range order[i0:max(i0, i1)] {
			row := live.rows[2*b.ID*live.words:]
			c.steps += len(across)
			for i, a := range across {
				w := a & row[i] & row[live.words+i]
				for x := w &^ was[i]; x != 0; x &= x - 1 {
					c.steps++
					runFrom[i*64+bits.TrailingZeros64(x)] = int32(start[b.ID])
				}
				for x := was[i] &^ w; x != 0; x &= x - 1 {
					k := i*64 + bits.TrailingZeros64(x)
					setRange(occupied, int(slotOf[k]), int(runFrom[k]), prevEnd)
				}
				was[i] = w
			}
			prevEnd = end[b.ID]
		}
		for i, w := range was {
			for ; w != 0; w &= w - 1 {
				k := i*64 + bits.TrailingZeros64(w)
				setRange(occupied, int(slotOf[k]), int(runFrom[k]), prevEnd)
			}
		}
	}
	// Bound the probes per slot. A colour too far back is left alone.
	colors := c.ints(slots)
	used := 0
	for slot := range slots {
		r0, r1 := occupied[2*slot], occupied[2*slot+1]
		color := max(0, used-24)
		for ; color < used; color++ {
			c.steps++
			if floating[color] == floating[slot] && occupied[2*color]&r0 == 0 && occupied[2*color+1]&r1 == 0 {
				occupied[2*color] |= r0
				occupied[2*color+1] |= r1
				break
			}
		}
		if color == used {
			occupied[2*color], occupied[2*color+1] = r0, r1
			floating[color] = floating[slot]
			used++
		}
		colors[slot] = color
	}
	if used < slots {
		c.steps += len(spilled[0]) + len(spilled[1])
		for _, class := range spilled {
			for _, it := range class {
				l := &c.locs[it.v.ID]
				l.spill = colors[l.spill]
			}
		}
	}
	return used
}

// assignSpillSlots assigns the physical spill slots after the registers
// are settled. Members of a spill class keep one slot. Other spills are
// met in order of start, including a resident interval evicted later in
// the scan. Its slot is reusable as soon as its interval has ended.
func (c *core) assignSpillSlots(sc *scanState, all []*interval) int {
	spills := len(sc.spilled[0]) + len(sc.spilled[1])
	if spills < 2 {
		return spills
	}
	// Only an edge whose two ends use slots has a slot-to-slot move.
	classes := sc.sclass
	c.steps += len(classes.pairs) / 2
	pairs := classes.pairs[:0]
	for i := 0; i < len(classes.pairs); i += 2 {
		a, b := classes.pairs[i], classes.pairs[i+1]
		if c.locs[classes.mem[a]].spill >= 0 && c.locs[classes.mem[b]].spill >= 0 {
			pairs = append(pairs, a, b)
		}
	}
	if len(pairs) == 0 {
		pairs = nil
	}
	classes.pairs = pairs
	var small []int32
	if len(pairs) > 0 && len(pairs) <= 2*64 {
		small = classes.smallGroups()
	}
	var dedicated []int
	if len(pairs) != 0 {
		dedicated = c.ints(len(sc.rec))
	}
	heap := c.words(spills)
	byClass := [2][]uint64{heap[:0:len(sc.spilled[0])], heap[len(sc.spilled[0]):][:0]}
	slots := 0
	c.steps += len(all)
	for _, it := range all {
		v := it.v
		loc := &c.locs[v.ID]
		if loc.spill < 0 {
			continue
		}
		k := b2i(isFloat(v))
		r := -1
		if small != nil {
			if m := sc.rec[v.ID].mid; m > 0 {
				r = int(small[m-1]) - 1
			}
		} else if len(pairs) > 0 {
			r = classes.root(v)
		}
		if r >= 0 {
			if dedicated[r] == 0 {
				slots++
				dedicated[r] = slots
			}
			loc.spill = dedicated[r] - 1
			continue
		}
		h := byClass[k]
		if len(h) > 0 && int(h[0]>>32) < it.start {
			slot := int(uint32(h[0]))
			loc.spill = slot
			e := uint64(it.end)<<32 | uint64(slot)
			i := 0
			for {
				l := 2*i + 1
				if l >= len(h) {
					break
				}
				if r := l + 1; r < len(h) && h[r] < h[l] {
					l = r
				}
				if e <= h[l] {
					break
				}
				c.steps++
				h[i] = h[l]
				i = l
			}
			h[i] = e
		} else {
			loc.spill = slots
			e := uint64(it.end)<<32 | uint64(slots)
			slots++
			h = append(h, 0)
			i := len(h) - 1
			for i > 0 {
				up := (i - 1) / 2
				if h[up] <= e {
					break
				}
				c.steps++
				h[i] = h[up]
				i = up
			}
			h[i] = e
			byClass[k] = h
		}
	}
	return slots
}

// smallGroups joins small sets of spill pairs directly. It checks the
// members of each class against the other's, without ordering them in
// the dominator tree. A zero result entry is a member with no partner.
// On exhausting the probe budget the usual dominance walk takes over.
func (sc *spillClasses) smallGroups() []int32 {
	c, n := sc.c, len(sc.mem)
	roots := c.int32s(n)
	next, tail := c.int32s(n), c.int32s(n)
	for _, m := range sc.pairs {
		roots[m], tail[m] = m+1, m
	}
	work := 4 * (len(sc.pairs) + len(sc.rec))
	for i := 0; i < len(sc.pairs); i += 2 {
		root, other := roots[sc.pairs[i]]-1, roots[sc.pairs[i+1]]-1
		if root == other {
			continue
		}
		conflict := false
		for p := root + 1; p != 0 && !conflict; p = next[p-1] {
			for q := other + 1; q != 0; q = next[q-1] {
				work--
				c.steps++
				if work <= 0 {
					return nil
				}
				if sc.spillsOverlap(sc.mem[p-1], sc.mem[q-1]) {
					conflict = true
					break
				}
			}
		}
		if !conflict {
			for q := other + 1; q != 0; q = next[q-1] {
				roots[q-1] = root + 1
			}
			next[tail[root]] = other + 1
			tail[root] = tail[other]
		}
	}
	for _, m := range sc.pairs {
		if r := roots[m]; r != 0 && next[r-1] == 0 {
			roots[m] = 0
		}
	}
	return roots
}

// spillsOverlap checks the definitions in both directions. In different
// blocks, strict SSA requires a value live at the other definition to
// enter that block. Phis in the same block are defined together.
func (sc *spillClasses) spillsOverlap(a, b int32) bool {
	x, y := &sc.iv[a], &sc.iv[b]
	if x.end < y.start || y.end < x.start {
		return false
	}
	bx, by := int32(x.v.Block.ID), int32(y.v.Block.ID)
	px, py := int32(sc.pos[a]), int32(sc.pos[b])
	xphi, yphi := x.v.Op == ssa.OpPhi, y.v.Op == ssa.OpPhi
	if xphi {
		px = int32(sc.start[bx])
	}
	if yphi {
		py = int32(sc.start[by])
	}
	return (bx != by || px <= py) && sc.liveAtDef(int(a), bx, by, py, yphi) ||
		(bx != by || py <= px) && sc.liveAtDef(int(b), by, bx, px, xphi)
}
