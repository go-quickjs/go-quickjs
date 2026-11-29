package ssa

// Loops and what they do.
//
// A loop is a header, a block a back edge goes to, and its body: the blocks that
// reach one of its back edges' sources without passing the header. The
// loops of a function nest -- a loop's header is in its parent's body --
// and loopForest finds them in one pass over the headers, innermost first:
// the blocks are in reverse post-order, each after its dominator, so an
// inner loop's header, which its outer one's dominates, comes later. A
// walk back from a header's back edges claims each block no inner loop
// has claimed for the header's loop, and steps over an inner loop -- its
// outermost one found so far -- to that loop's header, whose parent the
// header's loop becomes: every block is claimed once, and an inner loop's
// header is walked past once.
//
// A body block the header does not dominate makes the loop irreducible:
// something enters it but through the header. The JavaScript the builder
// takes has none -- a loop is entered at its header or at an entry block,
// which has no predecessors -- but what the summary says of such a loop
// is that it may do anything.
//
// The effects summary is, for each loop, the kill classes (facts.go) of
// every block of its body, its inner loops' included: what a fact known
// before the loop must not depend on to hold at its header, and so through
// the loop. A loop's own blocks' classes and its children's summaries are
// joined bottom-up, each class listed once a loop.

// loopForest is a function's loops.
type loopForest struct {
	// of is, by block ID, one past the index of the innermost loop whose
	// body holds the block, a header its own loop's; 0 for none.
	of []int32
	// header, parent and irreducible are by loop index, in the order found,
	// each loop after its inner ones: its header's block ID, one past its
	// parent's index (0 for an outermost loop), and whether a block of its
	// body is entered but through its header.
	header, parent []int32
	irreducible    []bool
	// up is the walk's: by loop index, one past the outermost loop it is
	// known to be in so far, 0 for itself -- found again with its path
	// halved.
	up   []int32
	work []*Block
	// kills and killAt are the summary: kills[killAt[2i]:killAt[2i+1]] the
	// classes of loop i's body. stamp is, by class, the last loop that
	// listed it, one past its index.
	kills, killAt, stamp []int32
}

// build finds f's loops, dom its dominator tree.
func (lf *loopForest) build(f *Func, dom *domTree) {
	n := len(f.Blocks)
	lf.of = growInt32(lf.of, n)
	lf.header, lf.parent, lf.irreducible, lf.up = lf.header[:0], lf.parent[:0], lf.irreducible[:0], lf.up[:0]
	for id := n - 1; id >= 0; id-- {
		h := f.Blocks[id]
		if dom.idom[id] == -2 || !hasBackedge(dom, h) {
			continue
		}
		l := int32(len(lf.header))
		lf.header = append(lf.header, int32(id))
		lf.parent = append(lf.parent, 0)
		lf.irreducible = append(lf.irreducible, false)
		lf.up = append(lf.up, 0)
		if lf.of[id] != 0 {
			// A header an inner walk met as a body block cannot be: inner
			// headers come later. One a later header's walk claimed is
			// that loop's, irreducibly.
			continue
		}
		lf.of[id] = l + 1
		work := lf.work[:0]
		for i, p := range h.Preds {
			if backEdge(dom, h, i) {
				work = append(work, p)
			}
		}
		for len(work) > 0 {
			x := work[len(work)-1]
			work = work[:len(work)-1]
			if dom.idom[x.ID] == -2 {
				continue
			}
			if in := lf.of[x.ID]; in != 0 {
				inner := lf.outer(in - 1)
				if inner == l {
					continue
				}
				// An inner loop: this one is its parent, and the walk goes on
				// from its header's other predecessors.
				lf.parent[inner], lf.up[inner] = l+1, l+1
				ih := f.Blocks[lf.header[inner]]
				for i, p := range ih.Preds {
					if !backEdge(dom, ih, i) {
						work = append(work, p)
					}
				}
				continue
			}
			if !dom.dominates(h, x) {
				lf.irreducible[l] = true
				continue
			}
			lf.of[x.ID] = l + 1
			work = append(work, x.Preds...)
		}
		lf.work = work[:0]
	}
}

// backEdge reports whether h's i'th predecessor's edge is a back edge:
// one from a block h dominates, that runs. The builder's marks (Block's
// Backedge) are by PC, and may name a forward edge a loop's; an edge from
// an entry block, made after the blocks it enters, comes after its target
// in the blocks' order without closing a loop.
func backEdge(dom *domTree, h *Block, i int) bool {
	p := h.Preds[i]
	return dom.idom[p.ID] != -2 && dom.dominates(h, p)
}

// hasBackedge reports whether a back edge goes to h.
func hasBackedge(dom *domTree, h *Block) bool {
	for i := range h.Preds {
		if backEdge(dom, h, i) {
			return true
		}
	}
	return false
}

// outer is the outermost loop loop l is known to be in, l itself if none:
// the walk's up links, each halved as it is followed.
func (lf *loopForest) outer(l int32) int32 {
	for lf.up[l] != 0 {
		u := lf.up[l] - 1
		if uu := lf.up[u]; uu != 0 {
			lf.up[l] = uu
		}
		l = u
	}
	return l
}

// loopOf is the innermost loop holding block id, its index, or -1.
func (lf *loopForest) loopOf(id int) int {
	return int(lf.of[id]) - 1
}

// summarize makes each loop's effects summary from what each block kills,
// own(id) its classes, nclass the number of classes.
func (lf *loopForest) summarize(f *Func, nclass int, own func(id int) []int32) {
	nl := len(lf.header)
	lf.killAt = growInt32(lf.killAt, 2*nl)
	lf.kills = lf.kills[:0]
	lf.stamp = growInt32(lf.stamp, nclass)
	// Each loop's own blocks' classes, in a list of its own; then, loops
	// in the order found, each after its children, its children's.
	firstBlock, nextBlock := f.ints(nl), f.ints(len(f.Blocks))
	for i := range firstBlock {
		firstBlock[i] = -1
	}
	for id := len(f.Blocks) - 1; id >= 0; id-- {
		if l := lf.of[id]; l != 0 {
			nextBlock[id], firstBlock[l-1] = firstBlock[l-1], id
		}
	}
	firstChild, nextChild := f.ints(nl), f.ints(nl)
	for i := range firstChild {
		firstChild[i] = -1
	}
	for l := nl - 1; l >= 0; l-- {
		if p := lf.parent[l]; p != 0 {
			nextChild[l], firstChild[p-1] = firstChild[p-1], l
		}
	}
	for l := range nl {
		start := int32(len(lf.kills))
		stamp := int32(l + 1)
		add := func(c int32) {
			if lf.stamp[c] != stamp {
				lf.stamp[c] = stamp
				lf.kills = append(lf.kills, c)
			}
		}
		if lf.irreducible[l] {
			add(memoryClass)
		}
		for id := firstBlock[l]; id >= 0; id = nextBlock[id] {
			for _, c := range own(id) {
				add(c)
			}
		}
		for c := firstChild[l]; c >= 0; c = nextChild[c] {
			for _, k := range lf.kills[lf.killAt[2*c]:lf.killAt[2*c+1]] {
				add(k)
			}
		}
		lf.killAt[2*l], lf.killAt[2*l+1] = start, int32(len(lf.kills))
	}
}

// effects are the kill classes of loop l's body (summarize).
func (lf *loopForest) effects(l int) []int32 {
	return lf.kills[lf.killAt[2*l]:lf.killAt[2*l+1]]
}

// growInt32 is s cleared, n long.
func growInt32(s []int32, n int) []int32 {
	if cap(s) < n {
		return make([]int32, n)
	}
	s = s[:n]
	clear(s)
	return s
}

// bytes is what the forest's tables keep.
func (l *loopForest) bytes() int {
	return capBytes(l.of) + capBytes(l.header) + capBytes(l.parent) + capBytes(l.irreducible) + capBytes(l.up) + capBytes(l.work) +
		capBytes(l.kills) + capBytes(l.killAt) + capBytes(l.stamp)
}
