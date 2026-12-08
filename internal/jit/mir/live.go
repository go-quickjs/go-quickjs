package mir

import (
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// blockLiveness is allocate's block-level liveness: for each value with a
// use in another block than its own (rec's xhead), lo, the first position
// of a block it is live into, and hi, the last position of a block it is
// live into (the block's start) or out of (its end), by value ID; -1 for
// the others. Its sets, each block's at its start (in) and at its end
// (out), by block ID, which lb answers, are the spill classes' too
// (spillClasses); nil where no value is used in another block than its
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
// its successors' until none changes, the sets ir.LiveBuilder's
// persistent ones, which share what a block leaves as it is. The sets'
// extents are then read along the layout, each set against the one
// before it: a value's last position is where it first appears going
// back from the layout's end, its first where it first appears going
// forward -- what the sets change from block to block, not what they
// hold. A walk of each value's blocks back from its uses had taken as
// many steps as there are values live in each block, summed over the
// blocks: n values live across a loop of 2n blocks took 2n² steps.
func (c *core) blockLiveness(rec []useRec, xuses []xuse, inOrder []bool, start, end []int, nb int) (lo, hi []int, in, out []ir.LiveSet, lb *ir.LiveBuilder) {
	nv := len(rec)
	lo, hi = c.ints(nv), c.ints(nv)
	for i := range lo {
		lo[i], hi[i] = -1, -1
	}
	// Each block's changes, by block ID (opAt): the values made in it
	// taken out, those used in it put in, in order of their IDs, which
	// ApplySorted wants and the loop below gives, filling each block's in
	// ascending value ID -- the two never of one value, whose uses in its
	// own block are no xuses.
	opAt := c.int32s(nb + 1)
	live := 0
	for id := range rec {
		r := &rec[id]
		if r.def <= 0 || r.xhead == 0 {
			continue
		}
		live++
		opAt[r.def]++
		for u := r.xhead; u != 0; u = xuses[u-1].next {
			opAt[xuses[u-1].b.ID+1]++
		}
	}
	if live == 0 {
		return lo, hi, nil, nil, nil
	}
	for k := range nb {
		opAt[k+1] += opAt[k]
	}
	ops := c.liveOps(int(opAt[nb]))
	fill := c.int32s(nb)
	copy(fill, opAt[:nb])
	for id := range rec {
		r := &rec[id]
		if r.def <= 0 || r.xhead == 0 {
			continue
		}
		d := r.def - 1
		ops[fill[d]] = ir.LiveOp{Slot: int32(id), Clear: true}
		fill[d]++
		for u := r.xhead; u != 0; u = xuses[u-1].next {
			b := xuses[u-1].b.ID
			ops[fill[b]] = ir.LiveOp{Slot: int32(id)}
			fill[b]++
		}
	}
	lb = c.liveBuilder(nv)
	in, out = c.liveSets(nb), c.liveSets(nb)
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
			p := end[b.ID]
			lb.Added(prev, s, func(id int) bool {
				if hi[id] < 0 {
					hi[id] = p
				}
				return true
			})
			prev = s
		}
		if s := in[b.ID]; s != prev {
			p := start[b.ID]
			lb.Added(prev, s, func(id int) bool {
				if hi[id] < 0 {
					hi[id] = p
				}
				return true
			})
			prev = s
		}
	}
	// Forward, each block's start: its first.
	prev = lb.Empty()
	for _, b := range c.order {
		if s := in[b.ID]; s != prev {
			p := start[b.ID]
			lb.Added(prev, s, func(id int) bool {
				if lo[id] < 0 {
					lo[id] = p
				}
				return true
			})
			prev = s
		}
	}
	return lo, hi, in, out, lb
}
