package mir

import "github.com/go-quickjs/go-quickjs/internal/jit/ssa"

// coalesceLocalPhis puts a predecessor's last local computation directly
// in the register its successor expects, where that register is dead for
// the rest of the block. A linear interval spanning the block may be
// live on another path alone.
func (c *core) coalesceLocalPhis(sc *scanState, live blockSets, end []int, xuses []xuse) {
	var want []byte
	var blocks []bool
	const mixed = 255
	for _, b := range c.order {
		for _, p := range b.Values {
			if p.Op != ssa.OpPhi {
				break
			}
			if isFloat(p) || !c.hasLoc[p.ID] {
				continue
			}
			pl := c.locs[p.ID]
			for i, v := range p.Args {
				pred := b.Preds[i]
				if !sc.inOrder[pred.ID] || v.Block != pred || v.Op == ssa.OpPhi || isFloat(v) || !c.hasLoc[v.ID] || sc.rec[v.ID].xhead != 0 {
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
	var budgetRegs uint32
	for i := range c.budgets {
		if r := c.budgetReg(i); r >= 0 {
			budgetRegs |= 1 << r
		}
	}
	work := 4 * len(sc.rec)
	calls := sc.saves.pos
	for _, b := range c.order {
		if !blocks[b.ID] {
			continue
		}
		var busy [32]int
		last := end[b.ID]
		lastCall := -1
		for len(calls) > 0 && int(calls[0]) <= last {
			lastCall = int(calls[0])
			calls = calls[1:]
		}
		live.eachIn(b.ID, func(id int) bool {
			work--
			if r := c.locs[id].reg; c.hasLoc[id] && r >= 0 && sc.rec[id].slot&slotFloat == 0 {
				if live.has(b.ID, id, true) {
					busy[r] = last
				} else {
					// Phi uses at predecessor ends and uses in the block
					// can be in separate records for the same block.
					for h := sc.rec[id].xhead; h != 0 && work > 0 && busy[r] < last; {
						u := xuses[h-1]
						work--
						if u.bid == int32(b.ID) {
							busy[r] = max(busy[r], int(u.at))
						}
						h = u.next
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
			if !c.hasLoc[v.ID] || r < 0 || isFloat(v) {
				continue
			}
			to := min(last, int(sc.rec[v.ID].end))
			if live.has(b.ID, v.ID, true) {
				to = last
			}
			busy[r] = max(busy[r], to)
		}
		for _, v := range b.Values {
			w := want[v.ID]
			if w == 0 || w == mixed {
				continue
			}
			r := int(w) - 1
			if budgetRegs&(1<<r) != 0 || max(busy[r], lastCall) >= int(sc.rec[v.ID].start) || c.locs[v.ID].reg == r {
				continue
			}
			c.setLoc(v, loc{reg: r, spill: -1})
			if c.opts.CheckAllocations {
				if c.localPhi == nil {
					c.localPhi = c.bools(len(c.locs))
				}
				c.localPhi[v.ID] = true
			}
			busy[r] = last
		}
	}
	c.steps += 4*len(sc.rec) - work
}
