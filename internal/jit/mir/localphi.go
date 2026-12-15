package mir

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// coalesceLocalPhis puts a predecessor's last local computation (or local
// phi feeding a successor phi) directly in the register its successor
// expects, where that register is dead for the rest of the block. A linear
// interval spanning the block may be live on another path alone.
func (c *core) coalesceLocalPhis(sc *scanState, live blockSets, end []int, xuses []xuse) {
	var budgetRegs uint32
	for i := range c.budgets {
		if r := c.budgetReg(i); r >= 0 {
			budgetRegs |= 1 << r
		}
	}

	// First pass: re-home a single-block phi (e.g. a switch/diamond merge
	// phi feeding a loop header phi) into its successor phi's register when
	// that register is unused throughout the merge block.
	for _, b := range c.phiBlocks {
		for _, p := range b.Values {
			if p.Op != ssa.OpPhi {
				break
			}
			if !c.hasLoc[p.ID] {
				continue
			}
			pl := c.locs[p.ID]
			if pl.reg < 0 || pl.spill >= 0 {
				continue
			}
			pf := isFloat(p)
			k := b2i(pf)
			if k == 0 && budgetRegs&(1<<pl.reg) != 0 {
				continue
			}
			for i, v := range p.Args {
				pred := b.Preds[i]
				if !sc.inOrder[pred.ID] || v.Block != pred || v.Op != ssa.OpPhi || sc.phiOf[v.ID] != p || isFloat(v) != pf || !c.hasLoc[v.ID] || sc.rec[v.ID].xhead != 0 {
					continue
				}
				l := c.locs[v.ID]
				if l.reg < 0 || l.spill >= 0 || l.reg == pl.reg {
					continue
				}
				// Check whether pl.reg is completely free in pred.
				if c.regUsedInBlock(pred, pl.reg, pf, sc, live, end[pred.ID]) {
					continue
				}
				c.setLoc(v, loc{reg: pl.reg, spill: -1})
				if c.opts.CheckAllocations {
					if c.localPhi == nil {
						c.localPhi = c.bools(len(c.locs))
					}
					c.localPhi[v.ID] = true
				}
			}
		}
	}

	var want []byte
	var blocks []bool
	const mixed = 255
	for _, b := range c.phiBlocks {
		for _, p := range b.Values {
			if p.Op != ssa.OpPhi {
				break
			}
			if !c.hasLoc[p.ID] {
				continue
			}
			pl := c.locs[p.ID]
			pf := isFloat(p)
			for i, v := range p.Args {
				pred := b.Preds[i]
				if !sc.inOrder[pred.ID] || v.Block != pred || v.Op == ssa.OpPhi || isFloat(v) != pf || !c.hasLoc[v.ID] || sc.rec[v.ID].xhead != 0 {
					continue
				}
				l := c.locs[v.ID]
				if l.reg >= 0 && l.spill >= 0 || memOperand(v) {
					continue
				}
				if want == nil {
					want, blocks = c.bytes(len(c.locs)), c.bools(len(end))
				}
				w := byte(mixed)
				if pl.reg >= 0 && pl.spill < 0 {
					w = byte(pl.reg + 1)
				}
				if want[v.ID] != 0 && want[v.ID] != w {
					w = mixed
				}
				want[v.ID] = w
				if w != mixed && l.reg != pl.reg {
					blocks[pred.ID] = true
				}
			}
		}
	}
	if blocks == nil {
		return
	}
	work := 4 * len(sc.rec)
	calls := sc.saves.pos
	for _, b := range c.order {
		if !blocks[b.ID] {
			continue
		}
		var busy [2][32]int
		var busyID [2][32]int32
		last := end[b.ID]
		lastCall := -1
		for len(calls) > 0 && int(calls[0]) <= last {
			lastCall = int(calls[0])
			calls = calls[1:]
		}
		live.eachIn(b.ID, func(id int) bool {
			work--
			if r := c.locs[id].reg; c.hasLoc[id] && r >= 0 {
				k := b2i(sc.rec[id].slot&slotFloat != 0)
				if live.has(b.ID, id, true) {
					busy[k][r] = last
					busyID[k][r] = -1
				} else {
					// Phi uses at predecessor ends and uses in the block
					// can be in separate records for the same block.
					at := 0
					for h := sc.rec[id].xhead; h != 0 && work > 0 && at < last; {
						u := xuses[h-1]
						work--
						if u.bid == int32(b.ID) {
							at = max(at, int(u.at))
						}
						h = u.next
					}
					if at > busy[k][r] {
						busy[k][r] = at
						busyID[k][r] = int32(id)
					} else if at == busy[k][r] && at > 0 {
						busyID[k][r] = -1
					}
				}
			}
			return work > 0
		})
		if work <= 0 {
			break
		}
		for _, v := range b.Values {
			r := c.locs[v.ID].reg
			if !c.hasLoc[v.ID] || r < 0 {
				continue
			}
			k := b2i(isFloat(v))
			to := min(last, int(sc.rec[v.ID].end))
			if live.has(b.ID, v.ID, true) {
				to = last
			}
			if to >= busy[k][r] {
				busy[k][r] = to
				busyID[k][r] = -1
			}
		}
		for _, v := range b.Values {
			w := want[v.ID]
			if w == 0 || w == mixed {
				continue
			}
			r := int(w) - 1
			k := b2i(isFloat(v))
			if (k == 0 && budgetRegs&(1<<r) != 0) || lastCall >= int(sc.rec[v.ID].start) || c.locs[v.ID].reg == r {
				continue
			}
			start := int(sc.rec[v.ID].start)
			if busy[k][r] > start {
				continue
			}
			if busy[k][r] == start {
				id := busyID[k][r]
				if id < 0 || !slices.ContainsFunc(c.reusableOperands(v), func(a *ssa.Value) bool { return int32(a.ID) == id }) {
					continue
				}
			}
			c.setLoc(v, loc{reg: r, spill: -1})
			if c.opts.CheckAllocations {
				if c.localPhi == nil {
					c.localPhi = c.bools(len(c.locs))
				}
				c.localPhi[v.ID] = true
			}
			busy[k][r] = last
			busyID[k][r] = -1
		}
	}
	c.steps += 4*len(sc.rec) - work
}

// regUsedInBlock reports whether register reg (of class float) is live-in,
// defined in, or crossed by a saving call in block b.
func (c *core) regUsedInBlock(b *ssa.Block, reg int, float bool, sc *scanState, live blockSets, blockEnd int) bool {
	k := b2i(float)
	used := false
	live.eachIn(b.ID, func(id int) bool {
		if c.hasLoc[id] && c.locs[id].reg == reg && b2i(sc.rec[id].slot&slotFloat != 0) == k {
			used = true
			return false
		}
		return true
	})
	if used {
		return true
	}
	for _, v := range b.Values {
		if c.hasLoc[v.ID] && c.locs[v.ID].reg == reg && isFloat(v) == float {
			return true
		}
	}
	// Avoid moving a phi into a register across a saving call in b: a
	// call at or past the block's first position and not past its end.
	if len(b.Values) > 0 && len(sc.saves.pos) > 0 {
		bStart := int32(sc.start[b.ID])
		pos := sc.saves.pos
		lo, hi := 0, len(pos)
		for lo < hi {
			m := int(uint(lo+hi) >> 1)
			if pos[m] < bStart {
				lo = m + 1
			} else {
				hi = m
			}
		}
		if lo < len(pos) && int(pos[lo]) <= blockEnd {
			return true
		}
	}
	return false
}
