package mir

import (
	"math/bits"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// blockLiveness is allocate's block-level liveness: for each value with a
// use in another block than its own (rec's xhead), lo, the first position
// of a block it is live into, and hi, the last position of a block it is
// live into (the block's start) or out of (its end), by value ID; -1 for
// the others. Its sets, each block's at its start (in) and at its end
// (out), by block ID, which blockSets answers, are the spill classes' too
// (spillClasses); empty where no value is used in another block than its
// own. A value is live into each block from which a use of it in
// another block is reached without passing its own block, and out of each
// predecessor of such a block -- the graph's edges each laid-out block's
// successors that are laid out too (inOrder), read from its Succs, which
// relies on every edge there having its entry in the successor's Preds:
// a block is looked at again when one of its successors' sets changes,
// found through that successor's Preds.
//
// It is a backward dataflow over the blocks, as the slot liveness is
// (compile's liveRegs): each block's set at its start found again from
// its successors' until none changes, using dense words or ir.LiveBuilder's
// persistent sets according to their size. The sets'
// extents are then read along the layout, each set against the one
// before it: a value's last position is where it first appears going
// back from the layout's end, its first where it first appears going
// forward -- what the sets change from block to block, not what they
// hold. A walk of each value's blocks back from its uses had taken as
// many steps as there are values live in each block, summed over the
// blocks: n values live across a loop of 2n blocks took 2n² steps.
func (c *core) blockLiveness(rec []useRec, xuses []xuse, inOrder []bool, start, end []int, nb int) (lo, hi []int, sets blockSets) {
	nv := len(rec)
	lo, hi = c.ints(nv), c.ints(nv)
	for i := range lo {
		lo[i], hi[i] = -1, -1
	}
	live, minID, maxID := 0, nv, -1
	for id := range rec {
		r := &rec[id]
		if r.def <= 0 || r.xhead == 0 {
			continue
		}
		if live == 0 {
			minID = id
		}
		maxID = id
		live++
	}
	if live == 0 {
		return lo, hi, blockSets{}
	}
	// A dense row numbers only values with cross-block uses. Bound
	// its work and storage by the size of the sparse input: a large
	// function with sparse uses keeps the persistent sets below.
	words := (live + 63) / 64
	if nb <= (nv+len(xuses))/words && nb <= (1<<16)/words {
		return lo, hi, c.denseLiveness(rec, xuses, inOrder, start, end, lo, hi, live, words)
	}
	return lo, hi, c.sparseLiveness(rec, xuses, inOrder, start, end, lo, hi, minID, maxID)
}

// sparseLiveness is blockLiveness's sets where dense rows would be too
// large: each block's live-in and live-out values as the persistent sets
// of an ir.LiveBuilder, made from each block's changes, the values it
// makes taken out and those it uses put in, by ID between minID and maxID.
func (c *core) sparseLiveness(rec []useRec, xuses []xuse, inOrder []bool, start, end, lo, hi []int, minID, maxID int) blockSets {
	nb, nv := len(inOrder), len(rec)
	// Each block's changes, by block ID (opAt): the values made in it
	// taken out, those used in it put in, in order of their IDs, which
	// ApplySorted wants and the loop below gives, filling each block's in
	// ascending value ID -- the two never of one value, whose uses in its
	// own block are no xuses.
	opAt := c.int32s(nb + 1)
	for id := minID; id <= maxID; id++ {
		r := &rec[id]
		if r.def <= 0 || r.xhead == 0 {
			continue
		}
		opAt[r.def]++
		for u := r.xhead; u != 0; u = xuses[u-1].next {
			opAt[xuses[u-1].bid+1]++
		}
	}
	for k := range nb {
		opAt[k+1] += opAt[k]
	}
	ops := c.liveOps(int(opAt[nb]))
	fill := c.int32s(nb)
	copy(fill, opAt[:nb])
	for id := minID; id <= maxID; id++ {
		r := &rec[id]
		if r.def <= 0 || r.xhead == 0 {
			continue
		}
		d := r.def - 1
		ops[fill[d]] = ir.LiveOp{Slot: int32(id), Clear: true}
		fill[d]++
		for u := r.xhead; u != 0; u = xuses[u-1].next {
			b := xuses[u-1].bid
			ops[fill[b]] = ir.LiveOp{Slot: int32(id)}
			fill[b]++
		}
	}
	lb := c.liveBuilder(nv)
	in, out := c.liveSets(nb), c.liveSets(nb)
	dirty := c.bools(nb)
	for _, b := range c.order {
		dirty[b.ID] = true
	}
	for changed := true; changed; {
		changed = false
		// A round looks at every block: as many rounds as the loops
		// nest deep, not as there are loops.
		c.steps += len(c.order)
		for i := len(c.order) - 1; i >= 0; i-- {
			b := c.order[i]
			if !dirty[b.ID] {
				continue
			}
			dirty[b.ID] = false
			// Its set at its end: its one laid-out successor's set at its
			// start, shared as it is, or the union of them all, made in an
			// edit of its own.
			var o ir.LiveSet
			nsucc := 0
			for _, t := range b.Succs {
				if !inOrder[t.ID] {
					continue
				}
				nsucc++
				if nsucc == 1 {
					o = in[t.ID]
				} else {
					if nsucc == 2 {
						lb.Edit()
					}
					o = lb.Union(o, in[t.ID])
				}
			}
			out[b.ID] = o
			op0, op1 := opAt[b.ID], opAt[b.ID+1]
			c.steps += int(op1-op0) + nsucc
			// Its set at its start: the one at its end changed by its
			// operations, or that same set where it has none.
			s := o
			if op0 != op1 {
				// The edit's nodes are this set's alone, leaving out[b.ID]
				// untouched while ApplySorted changes its own nodes in place.
				lb.Edit()
				s = lb.ApplySorted(o, ops[op0:op1])
			}
			if lb.Equal(s, in[b.ID]) {
				continue
			}
			in[b.ID], changed = s, true
			for _, p := range b.Preds {
				if inOrder[p.ID] {
					dirty[p.ID] = true
				}
			}
		}
	}
	// Back from the layout's end, each block's end and then its start:
	// a value's last position is the first met where it is live. A set
	// the same as the one before it adds nothing, and is passed over.
	prev := lb.Empty()
	for i := len(c.order) - 1; i >= 0; i-- {
		b := c.order[i]
		if s := out[b.ID]; s != prev {
			lb.FillAdded(prev, s, hi, end[b.ID])
			prev = s
		}
		if s := in[b.ID]; s != prev {
			lb.FillAdded(prev, s, hi, start[b.ID])
			prev = s
		}
	}
	// Forward, each block's start: its first.
	prev = lb.Empty()
	for _, b := range c.order {
		if s := in[b.ID]; s != prev {
			lb.FillAdded(prev, s, lo, start[b.ID])
			prev = s
		}
	}
	return blockSets{in: in, out: out, builder: lb}
}

// blockSets holds liveness at each end of a block. Dense sets have
// consecutive bits for the values used across blocks; persistent sets
// use SSA IDs directly.
type blockSets struct {
	in, out    []ir.LiveSet
	builder    *ir.LiveBuilder
	rows       valueSet
	words      int
	ids, index []int32
	holeMask   valueSet
	hasHoles   bool
}

// has reports whether value id is live into block b, or out of it if out.
func (s *blockSets) has(b, id int, out bool) bool {
	if s.words != 0 {
		row := 2 * b
		if out {
			row++
		}
		k := s.index[id]
		return k != 0 && s.rows[row*s.words:].has(int(k-1))
	}
	if s.builder == nil {
		return false
	}
	if out {
		return s.builder.Has(s.out[b], id)
	}
	return s.builder.Has(s.in[b], id)
}

// eachIn calls yield with each value live into block b, until it returns
// false.
func (s *blockSets) eachIn(b int, yield func(int) bool) {
	if s.words == 0 {
		if s.builder != nil {
			s.builder.Added(s.builder.Empty(), s.in[b], yield)
		}
		return
	}
	for i, w := range s.rows[2*b*s.words : (2*b+1)*s.words] {
		for ; w != 0; w &= w - 1 {
			if !yield(int(s.ids[64*i+bits.TrailingZeros64(w)])) {
				return
			}
		}
	}
}

// denseLiveness solves in = gen | (out &^ kill) a word at a time.
// The two rows per block are its live-in and live-out sets. They remain
// available to phi interference and to the loop poll's rehoming walk.
func (c *core) denseLiveness(rec []useRec, xuses []xuse, inOrder []bool, start, end, lo, hi []int, live, words int) blockSets {
	nb := len(inOrder)
	sets := blockSets{rows: c.words(2 * words * nb), words: words, index: c.int32s(len(rec)), ids: c.int32s(live)}
	gen, kill := c.words(words*nb), c.words(words*nb)
	k := 0
	for id := range rec {
		r := &rec[id]
		if r.def <= 0 || r.xhead == 0 {
			continue
		}
		sets.index[id], sets.ids[k] = int32(k+1), int32(id)
		kill[int(r.def-1)*words:].add(k)
		for u := r.xhead; u != 0; u = xuses[u-1].next {
			gen[int(xuses[u-1].bid)*words:].add(k)
		}
		k++
	}
	dirty := c.bools(nb)
	copy(dirty, inOrder)
	for changed := true; changed; {
		changed = false
		for i := len(c.order) - 1; i >= 0; i-- {
			b := c.order[i]
			if !dirty[b.ID] {
				continue
			}
			dirty[b.ID] = false
			at := b.ID * words
			row := sets.rows[2*at:]
			for _, t := range b.Succs {
				if !inOrder[t.ID] {
					continue
				}
				next := sets.rows[2*t.ID*words:]
				for j := range words {
					row[words+j] |= next[j]
				}
				c.steps += words
			}
			update := false
			for j := range words {
				w := gen[at+j] | (row[words+j] &^ kill[at+j])
				if row[j] != w {
					row[j] = w
					update = true
				}
			}
			if update {
				changed = true
				for _, p := range b.Preds {
					dirty[p.ID] = inOrder[p.ID]
				}
			}
		}
	}
	// The first set a bit enters going forwards supplies lo; going
	// backwards the first of either end of a block supplies hi.
	for j := range words {
		var seenLo, seenHi uint64
		// A value has a hole (holeMask) where it is live into a block laid
		// out after one it is neither live into nor made in, itself after
		// one it is live into or made in: seen are the values met live or
		// made, gap those in such a run of blocks since. Its live ranges
		// (buildLiveRanges) are then two or more. One made again after a
		// gap -- a block laid out before its definition's that it is live
		// into, round a loop -- has one range across it, nor does one
		// that is not live out of a block but live into the next.
		var seen, gap, hadHole uint64
		ids := sets.ids[j*64:]
		for i, b := range c.order {
			in := sets.rows[2*b.ID*words+j]
			def := kill[b.ID*words+j]
			liveInOrDef := in | def
			hadHole |= in & gap
			gap = (gap | seen) &^ liveInOrDef
			seen |= liveInOrDef
			for w := in &^ seenLo; w != 0; w &= w - 1 {
				lo[ids[bits.TrailingZeros64(w)]] = start[b.ID]
			}
			seenLo |= in
			back := c.order[len(c.order)-1-i]
			at := 2*back.ID*words + j
			bout := sets.rows[at+words]
			for w := bout &^ seenHi; w != 0; w &= w - 1 {
				hi[ids[bits.TrailingZeros64(w)]] = end[back.ID]
			}
			seenHi |= bout
			bin := sets.rows[at]
			for w := bin &^ seenHi; w != 0; w &= w - 1 {
				hi[ids[bits.TrailingZeros64(w)]] = start[back.ID]
			}
			seenHi |= bin
		}
		if hadHole != 0 {
			if sets.holeMask == nil {
				sets.holeMask = c.words(words)
			}
			sets.holeMask[j] = hadHole
			sets.hasHoles = true
		}
	}
	return sets
}
