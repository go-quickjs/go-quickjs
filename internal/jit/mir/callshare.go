package mir

import (
	"iter"
	"math/bits"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// callShare is what the native calls' states of more than abi.MaxRecords
// slots share: the records of the values a call finds where every other
// does -- a keep cell, a spill slot, a constant, a slot of the frame no
// call writes --, by the nodes of the states' slots (ssa's SlotNode), as
// the exits' descriptions share theirs (exitNode). A call lists the rest
// itself. Of n values alive over n calls each call had listed all, n
// squared of them, and was not compiled.
//
// Its tables are the workspace's, kept from compile to compile, as the
// frame's CallRecs and CallTree are built in it.
type callShare struct {
	used bool
	// nodes are, by a node's ID, what callNode found of it.
	nodes []callNode
	// recHead chains, by slot, the records of the frame's CallRecs: the
	// last of the slot, and in recs, by record, the one before and whose
	// value each is, by ID; one more than its index, 0 for none.
	recHead []int32
	recs    []callRecOf
	// cellHead chains so, by keep cell, the leaves of the nodes with a
	// value that is read from the cell, or whose pointer word is.
	cellHead []int32
	leaves   []callLeaf
	// kids is callNode's stack of the entries of the nodes it is making,
	// and cells its list of a leaf's keep cells.
	kids  []uint32
	cells []int
	// last are the nodes the last call listed (callSharedNode), the
	// entries of CallTree's node lastOff: a call after it with the same
	// takes it.
	last        []uint32
	lastOff     uint32
	recBuf      []abi.CallRecord
	callTreeBuf []uint32
}

// callNode is what core's callNode found of a node of states' slots: its
// node in the frame's CallTree (off, 0 for one of no record), and whether
// a slot under it is each call's own to describe.
type callNode struct {
	off       uint32
	done, own bool
}

// callRecOf is whose value a shared record is, and the slot's one before.
type callRecOf struct {
	value int
	next  int32
}

// callLeaf is a leaf of states' slots with a value in a keep cell, its
// first slot, and the cell's one before.
type callLeaf struct {
	nd   *ssa.SlotNode
	base int
	next int32
}

// shareCalls is the compile's callShare, made ready at the first call with
// a long state.
func (c *core) shareCalls() *callShare {
	sh := c.callShare
	if sh == nil {
		if c.ws != nil {
			sh = &c.ws.callShare
			sh.release()
		} else {
			sh = &callShare{}
		}
		c.callShare = sh
		sh.used = true
		f := c.exitTables()
		f.CallRecs, f.CallTree = sh.recBuf[:0], sh.callTreeBuf[:0]
	}
	if n := c.f.NumSlotNodes(); len(sh.nodes) < n {
		sh.nodes = append(sh.nodes, make([]callNode, n-len(sh.nodes))...)
	}
	return sh
}

// release empties the tables a compile used, and lets go of its nodes.
func (sh *callShare) release() {
	if !sh.used {
		return
	}
	clear(sh.leaves)
	sh.used, sh.lastOff = false, 0
	for _, t := range []*[]int32{&sh.recHead, &sh.cellHead} {
		clear(*t)
		*t = (*t)[:0]
	}
	clear(sh.nodes)
	sh.nodes, sh.recs, sh.leaves = sh.nodes[:0], sh.recs[:0], sh.leaves[:0]
	sh.kids, sh.cells, sh.last = sh.kids[:0], sh.cells[:0], sh.last[:0]
}

// bytes is the memory the tables hold.
func (sh *callShare) bytes() int {
	return capBytes(sh.nodes) + capBytes(sh.recHead) + capBytes(sh.recs) + capBytes(sh.cellHead) + capBytes(sh.leaves) +
		capBytes(sh.kids) + capBytes(sh.cells) + capBytes(sh.last) + capBytes(sh.recBuf) + capBytes(sh.callTreeBuf)
}

// chainAt is t's head i, t grown to have it.
func chainAt(t *[]int32, i int) *int32 {
	if i >= len(*t) {
		*t = append(*t, make([]int32, i+1-len(*t))...)
	}
	return &(*t)[i]
}

// callSharesSlots is whether native calls share the records of state s's
// slots (callOwnSlots): one of more than abi.MaxRecords. Of a shorter state
// a call's own records describe them all.
func callSharesSlots(s *ssa.FrameState) bool {
	root, _ := s.Tree()
	return s.Len() > abi.MaxRecords && root != nil
}

// callOwnSlots are, of a native call's state s whose slots the calls share
// (callSharesSlots), those the call's own records describe, or leave out,
// in order: those the others' records cannot say (callShare), and the
// leaves' that have a slot from from up to s's own end, which the call
// treats apart. The others' nodes it adds to *shared. callKeep is the keep
// cell the call writes its result to, or -1: what a value has there is not
// what the call's records may name.
func (c *core) callOwnSlots(s *ssa.FrameState, from, callKeep int, shared *[]uint32) iter.Seq2[int, *ssa.Value] {
	root, height := s.Tree()
	sh := c.shareCalls()
	// The slots the call treats apart: a short run at the end of the
	// frame's own, and any whose value the call's own cell holds.
	type run struct{ lo, hi int }
	apart := []run{{from, s.Own()}}
	c.callNode(root, height, 0)
	if callKeep >= 0 && callKeep < len(sh.cellHead) {
		for k := sh.cellHead[callKeep]; k != 0; k = sh.leaves[k-1].next {
			if l := &sh.leaves[k-1]; leafOf(root, height, l.base) == l.nd {
				apart = append(apart, run{l.base, l.base + 1<<ssa.SlotShift})
			}
		}
	}
	return func(yield func(int, *ssa.Value) bool) {
		var walk func(nd *ssa.SlotNode, h, base int) bool
		walk = func(nd *ssa.SlotNode, h, base int) bool {
			x := c.callNode(nd, h, base)
			end := base + 1<<(ssa.SlotShift*(h+1))
			for _, a := range apart {
				x.own = x.own || base < a.hi && end > a.lo
			}
			if !x.own {
				if x.off != 0 {
					*shared = append(*shared, x.off)
				}
				return true
			}
			m := nd.Mask()
			for k := range bits.OnesCount64(m) {
				i := base + bits.TrailingZeros64(m)<<(ssa.SlotShift*h)
				m &= m - 1
				if h == 0 && !yield(i, nd.Vals()[k]) || h > 0 && !walk(nd.Kids()[k], h-1, i) {
					return false
				}
			}
			return true
		}
		walk(root, height, 0)
	}
}

// leafOf is the leaf of the slots under root, of height h, whose first
// slot is base, or nil.
func leafOf(root *ssa.SlotNode, h, base int) *ssa.SlotNode {
	if base>>(ssa.SlotShift*(h+1)) != 0 {
		return nil
	}
	nd := root
	for ; h > 0; h-- {
		bit := uint64(1) << (uint(base>>(ssa.SlotShift*h)) & (1<<ssa.SlotShift - 1))
		if nd.Mask()&bit == 0 {
			return nil
		}
		nd = nd.Kids()[bits.OnesCount64(nd.Mask()&(bit-1))]
	}
	return nd
}

// callNode describes node nd of calls' states' slots, of height h, whose
// first slot is base: once, every call whose state has it sharing the
// records (callShare).
func (c *core) callNode(nd *ssa.SlotNode, h, base int) callNode {
	sh := c.callShare
	x := sh.nodes[nd.ID()]
	if x.done {
		return x
	}
	x.done = true
	at := len(sh.kids)
	m := nd.Mask()
	if h > 0 {
		for _, kid := range nd.Kids() {
			y := c.callNode(kid, h-1, base+bits.TrailingZeros64(m)<<(ssa.SlotShift*h))
			m &= m - 1
			x.own = x.own || y.own
			if y.off != 0 {
				sh.kids = append(sh.kids, y.off)
			}
		}
	} else {
		sh.cells = sh.cells[:0]
		for _, v := range nd.Vals() {
			i := base + bits.TrailingZeros64(m)
			m &= m - 1
			if c.ownSlot(v, i) || c.captured(i) {
				continue
			}
			head := chainAt(&sh.recHead, i)
			k := *head
			for k != 0 && sh.recs[k-1].value != v.ID {
				k = sh.recs[k-1].next
			}
			if k == 0 {
				rec, r := abi.CallRecord{Slot: int32(i), Origin: -1, At: -1}, callRecord{slot: i, x: v, at: -1}
				c.stateRecord(&rec, &r, nil, -1)
				if r.num || r.ref {
					x.own = true
					break
				}
				f := c.exitTables()
				f.CallRecs = append(f.CallRecs, rec)
				sh.recs = append(sh.recs, callRecOf{v.ID, *head})
				k = int32(len(sh.recs))
				*head = k
			}
			sh.kids = append(sh.kids, uint32(k-1))
			if v.Shadow != nil {
				sh.cells = c.keepCellsOf(v.Shadow, sh.cells)
			}
		}
		if !x.own {
			for _, k := range sh.cells {
				head := chainAt(&sh.cellHead, k)
				if n := len(sh.leaves); n != 0 && *head == int32(n) && sh.leaves[n-1].nd == nd {
					continue
				}
				sh.leaves = append(sh.leaves, callLeaf{nd, base, *head})
				*head = int32(len(sh.leaves))
			}
		}
	}
	if !x.own {
		x.off = c.callTreeNode(sh.kids[at:], h == 0)
	}
	sh.kids = sh.kids[:at]
	sh.nodes[nd.ID()] = x
	return x
}

// keepCellsOf adds to cells the keep cells the pointer-word source s may
// be the address of: its own, or those of the sources a phi is of.
func (c *core) keepCellsOf(s *ssa.Value, cells []int) []int {
	c.shadowSeen = c.shadowSeen[:0]
	var walk func(s *ssa.Value)
	walk = func(s *ssa.Value) {
		if k, ok := keepCellIndex(s); ok {
			cells = append(cells, k)
		}
		if s == nil || s.Op != ssa.OpPhi {
			return
		}
		for _, id := range c.shadowSeen {
			if id == s.ID {
				return
			}
		}
		c.shadowSeen = append(c.shadowSeen, s.ID)
		for _, a := range s.Args {
			walk(a)
		}
	}
	walk(s)
	return cells
}

// callTreeNode adds a node of entries to the frame's CallTree, as
// exitTreeNode does to its Tree.
func (c *core) callTreeNode(entries []uint32, leaf bool) uint32 {
	if len(entries) == 0 {
		return 0
	}
	f := c.exitTables()
	if len(f.CallTree) == 0 {
		f.CallTree = append(f.CallTree, 0)
	}
	off := uint32(len(f.CallTree))
	f.CallTree = append(f.CallTree, uint32(len(entries))<<1|uint32(b2u(leaf)))
	f.CallTree = append(f.CallTree, entries...)
	return off
}

// callSharedNode is the node of the frame's CallTree with the nodes
// shared, which a call's state takes its records but its own from: the one
// before's where that took the same; 0 for none.
func (c *core) callSharedNode(shared []uint32) uint32 {
	switch len(shared) {
	case 0:
		return 0
	case 1:
		return shared[0]
	}
	sh := c.callShare
	if len(sh.last) == len(shared) {
		same := true
		for i, x := range shared {
			same = same && sh.last[i] == x
		}
		if same {
			return sh.lastOff
		}
	}
	sh.last, sh.lastOff = append(sh.last[:0], shared...), c.callTreeNode(shared, false)
	return sh.lastOff
}
