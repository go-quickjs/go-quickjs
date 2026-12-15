package mir

import (
	"math/bits"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A registerEdge is one phi input in a register, its weight and, during
// exchange, the next edge of each of its ends' components (1 plus the
// index of the end in the list of edges' ends).
type registerEdge struct {
	phi, input, weight int32
	next               [2]int32
}

// coalesceRegs picks disjoint register pairs with moves inside loops.
// A linear pass can exchange the names in all these pairs together.
// Edges elsewhere still count towards the gain of each exchange.
func (c *core) coalesceRegs(sc *scanState, all []*interval, inOrder []bool, most int) {
	if most == 0 || most > 1<<18 {
		return
	}
	var costs [2][]int32
	var small [2][32]int
	pairs := [2][]int{small[0][:0], small[1][:0]}
	var edges []registerEdge
	masks := c.loopMasks()
	if !c.hasRegisterMove(inOrder, masks) {
		return
	}
	if c.ws != nil {
		edges = c.ws.regEdges.Make(most)[:0]
	} else {
		edges = make([]registerEdge, 0, most)
	}
	for _, b := range c.phiBlocks {
		for _, p := range b.Values {
			if p.Op != ssa.OpPhi {
				break
			}
			if !c.hasLoc[p.ID] || c.locs[p.ID].reg < 0 {
				continue
			}
			k := b2i(isFloat(p))
			x := c.locs[p.ID].reg
			for i, a := range p.Args {
				if a == p || !inOrder[b.Preds[i].ID] || !c.hasLoc[a.ID] || c.locs[a.ID].reg < 0 || isFloat(a) != isFloat(p) {
					continue
				}
				y := c.locs[a.ID].reg
				w := int32(edgeWeights[min(3, bits.OnesCount64(masks[b.ID]&masks[b.Preds[i].ID]))])
				edges = append(edges, registerEdge{phi: int32(p.ID), input: int32(a.ID), weight: w})
				if x != y {
					key := min(x, y)*32 + max(x, y)
					if costs[k] == nil {
						costs[k] = c.int32s(32 * 32)
					}
					if costs[k][key] == 0 {
						pairs[k] = append(pairs[k], key)
					}
					costs[k][key] += w
				}
			}
		}
	}
	c.steps += len(edges)
	if len(pairs[0])+len(pairs[1]) == 0 {
		return
	}
	var chosen [2][32]byte
	// XOR with the two register numbers sends each to its partner.
	var xor [32]int
	// used is, by class, the registers of its pairs chosen.
	var used [2]uint32
	np := 0
	for k, pool := range pairs {
		u := &used[k]
		for range min(6, len(pool)) {
			best := -1
			c.steps += len(pool)
			for i, p := range pool {
				if *u&(1<<(p/32)|1<<(p%32)) == 0 && (best < 0 || costs[k][p] > costs[k][pool[best]]) {
					best = i
				}
			}
			if best < 0 {
				break
			}
			p := pool[best]
			x, y := p/32, p%32
			*u |= 1<<x | 1<<y
			np++
			chosen[k][x], chosen[k][y] = byte(np), byte(np)
			xor[np] = x ^ y
		}
	}
	c.exchangeRegisterPairs(sc, all, edges, &chosen, &xor, used)
}

// hasRegisterMove reports whether a phi's edge moves a value from one
// register to another that coalesceRegs may spare: one in a loop (an edge
// whose ends share a loop, by masks), or two anywhere else.
func (c *core) hasRegisterMove(inOrder []bool, masks []uint64) bool {
	nonLoop := 0
	for _, b := range c.phiBlocks {
		c.steps++
		for _, p := range b.Values {
			if p.Op != ssa.OpPhi {
				break
			}
			x := c.locs[p.ID].reg
			if !c.hasLoc[p.ID] || x < 0 {
				continue
			}
			for i, a := range p.Args {
				pred := b.Preds[i].ID
				if !inOrder[pred] || !c.hasLoc[a.ID] {
					continue
				}
				if y := c.locs[a.ID].reg; y >= 0 && y != x && isFloat(a) == isFloat(p) {
					if masks[b.ID]&masks[pred] != 0 {
						return true
					}
					nonLoop++
					if nonLoop >= 2 {
						return true
					}
				}
			}
		}
	}
	return false
}

// exchangeRegisterPairs exchanges the registers of each pair chosen, by
// class, wherever that saves the phi edges' moves more than it costs
// (edges' weights): the intervals in a pair's registers that overlap form
// a component, and either all its members exchange names or none do, so
// that no two values that live at once share a register. Components of
// disjoint pairs are independent, so one pass over the intervals of each
// class, in order of start, finds them all: those the scan gave a chosen
// register (scanState's gave) and still in it. A walk of every interval
// had looked at each's value for its register, most of them in another.
func (c *core) exchangeRegisterPairs(sc *scanState, all []*interval, edges []registerEdge, chosen *[2][32]byte, xor *[32]int, used [2]uint32) {
	groups := c.int32s(len(c.locs))
	heads, gains := c.int32s(len(all)+1), c.int32s(len(all)+1)
	pairOf := c.bytes(len(all) + 1)
	// members are the intervals in a chosen pair's registers, each its
	// value ID twice and its class, which alone the exchange renames.
	members := c.int32s(len(all))[:0]
	var last [32]int
	var group [32]int32
	var ng int32
	met := 0
	for k, want := range used {
		lo, hi := 0, sc.n-sc.floats
		if k != 0 {
			lo, hi = hi, sc.n
		}
		if want == 0 {
			continue
		}
		for j, g := range sc.gave[lo:hi] {
			r := int(g) - 1
			if r < 0 || want&(1<<r) == 0 {
				continue
			}
			met++
			it := sc.ord[lo+j]
			id := it.v.ID
			if c.locs[id].reg != r {
				// Spilled after the scan gave it the register.
				continue
			}
			p := chosen[k][r]
			if group[p] == 0 || last[p] < it.start {
				ng++
				group[p] = ng
				pairOf[ng] = p
			}
			last[p] = max(last[p], it.end)
			groups[id] = group[p]
			members = append(members, int32(2*id+k))
		}
	}
	c.steps += sc.n + met + len(members) + len(edges) + int(ng)
	for i := range edges {
		e := &edges[i]
		a, b := groups[e.phi], groups[e.input]
		if a == 0 || b == 0 || a == b {
			continue
		}
		x, y := c.locs[e.phi].reg, c.locs[e.input].reg
		if pairOf[a] != pairOf[b] {
			continue
		}
		w := e.weight
		if x == y {
			w = -w
		}
		gains[a] += w
		gains[b] += w
		e.next[0], heads[a] = heads[a], int32(2*i+1)
		e.next[1], heads[b] = heads[b], int32(2*i+2)
	}
	for g := int32(1); g <= ng; g++ {
		if gains[g] <= 0 {
			continue
		}
		for h := heads[g]; h != 0; {
			c.steps++
			end := h - 1
			e := &edges[end/2]
			h = e.next[end%2]
			other := groups[e.input]
			if end%2 != 0 {
				other = groups[e.phi]
			}
			if other <= g {
				continue
			}
			w := 2 * e.weight
			if c.locs[e.phi].reg == c.locs[e.input].reg {
				w = -w
			}
			gains[other] -= w
		}
	}
	for _, m := range members {
		if id := m >> 1; gains[groups[id]] > 0 {
			l := &c.locs[id]
			l.reg ^= xor[chosen[m&1][l.reg]]
		}
	}
}
