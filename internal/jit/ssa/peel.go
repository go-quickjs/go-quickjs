package ssa

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// Loop peeling.
//
// The builder builds each innermost loop it peels twice: once as the loop's
// first turn, its peeled iteration, then as the loop, as Maglev's graph
// builder visits a peeled loop's bytecode twice (PeelLoop,
// BuildLoopForPeeling, maglev-graph-builder.cc 15382-15553). The peeled
// iteration's blocks are a copy of the loop's, planned beside them over the
// same instructions (roleCopy): every edge into the loop from outside it
// goes to the copy, the copy's edges within the loop to its own blocks, its
// edges out of it to where the loop's go, and its back edges to the loop's
// header, which they reach through a block of their own that polls there
// (rolePoll), as the interpreter's first back edge counts toward its
// budget. The loop's header then has the copy's back edges and its own as
// its only predecessors. Braun's construction makes the phis where the two
// meet, at the header and at the loop's exits, and every exit is built at
// its own instruction from the slots there, as anywhere: an exit of the
// peeled iteration resumes the interpreter at its PC with its turn's
// values. A callee inlined in the loop is inlined in the copy too, its
// frame planned again (cloneFrame).
//
// What the copy buys: every check and load of the loop's body whose
// operand is defined outside the loop is dominated by its copy in the
// peeled iteration. Optimize's rounds then replace a body's guard of one
// operand -- an indexedof, an arrayof, an objectof, an unboxing -- with the
// peeled one, which dominates it (its repeated), and the loop runs without
// it.
//
// Which loops (peelable): Maglev's test, CalculatePredecessorCounts,
// maglev-graph-builder.cc 18006-18021: a loop innermost in its frame's
// code, not resumable -- no suspension inside it, as a generator's loops
// irreducible are -- whose header's instruction is not its back edge's, of
// fewer than maglev_loop_peeling_max_size bytes, 400, with the loops the
// compile peeled before it fewer than
// maglev_loop_peeling_max_size_cumulative, 900 (flag-definitions.h
// 654-657). The bytes are V8's bytecode's, estimated from the loop's own
// register instructions (ir.Program's Bytes), its header's to its back
// edge's: the callees inlined in it are not counted, but a callee's loops
// are candidates, each inlining of them counted, as each of Maglev's
// inlined graph builders peels its function's loops against the graph's
// total. A loop inside a peeled loop's copy is not peeled again: an
// innermost loop has none. Code compiled for a loop (Func's FrameAt) peels
// none before its header, which it does not build, and its entry at the
// header goes to the peeled iteration, as Maglev's builder for on-stack
// replacement begins its candidates at its entry point. A loop of a
// callback inlined while the blocks are filled (inlineCallback) is not
// peeled: its blocks are planned then.

const (
	// peelBytes and peelTotal are Maglev's bounds on a loop it peels and on
	// all it peels in a compile (maglev_loop_peeling_max_size and
	// maglev_loop_peeling_max_size_cumulative).
	peelBytes = 400
	peelTotal = 900
)

// PeelCounts are the builder's loop peeling's counts for a Func: the loops
// it peeled and the bytes of their instructions (peelable's unit), and the
// loops it did not, by the reason.
type PeelCounts struct {
	Loops, Bytes int
	// Inner is loops with a loop inside them; Resumable, loops that
	// suspend; Empty, loops of their back edge alone; Large, loops of
	// peelBytes or more; Total, loops past the compile's peelTotal; Keeps,
	// frames whose loops a build with its keep cells limited did not peel.
	Inner, Resumable, Empty, Large, Total, Keeps int
}

// peelLoops peels the innermost loops of fr's code (peelable), its blocks
// blockAt by PC and its callees inlined (by the PC of their call), once
// its blocks and their edges are planned, before those callees are: a
// callee inlined in a loop's copy is planned again (fr's copyInlined).
func (b *builder) peelLoops(fr *frame, blockAt []*Block, inlined map[int]*frame) {
	p := fr.p
	if p.Bytes == nil || b.translating || len(p.Maps) != len(p.Code) {
		return
	}
	n := len(p.Code)
	// end is, by header, its last back edge's PC plus one; next, by PC,
	// the first header after it, past the code for none.
	var end, next []int
	for pc, in := range p.Code {
		if (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target <= pc && reachable(p, pc) {
			if end == nil {
				end = b.f.ints(n + 1)
			}
			end[in.Target] = max(end[in.Target], pc+1)
		}
	}
	if end == nil {
		return
	}
	next = b.f.ints(n + 1)
	at := n
	for pc := n - 1; pc >= 0; pc-- {
		next[pc] = at
		if end[pc] != 0 {
			at = pc
		}
	}
	if b.f.KeepLimit > 0 {
		// A build again with its keep cells limited, after more were live
		// at once than the context has: a copy's would be more
		// (keepsApart).
		b.f.Peel.Keeps++
		return
	}
	root := fr == b.root
	for h := 0; h < n; h++ {
		if end[h] == 0 || blockAt[h] == nil || root && b.osr != 0 && h < b.osr {
			continue
		}
		e := end[h] - 1
		bytes, why := b.peelable(p, h, e, next[h])
		if why != nil {
			*why++
			continue
		}
		b.peelTotal += bytes
		b.f.Peel.Loops++
		b.f.Peel.Bytes += bytes
		b.peel(fr, blockAt, inlined, h, e)
	}
}

// peelable is the size of the loop of p with its header at h and its last
// back edge at e, the next header after h at next, and nil if it is to be
// peeled; or else the count of why not (PeelCounts).
func (b *builder) peelable(p *ir.Program, h, e, next int) (int, *int) {
	c := &b.f.Peel
	if next <= e {
		return 0, &c.Inner
	}
	for pc := h; pc <= e; pc++ {
		if p.Code[pc].Suspend {
			return 0, &c.Resumable
		}
	}
	rh, re := int(p.Maps[h].PC), int(p.Maps[e].PC)
	if rh >= re || re+1 >= len(p.Bytes) {
		return 0, &c.Empty
	}
	bytes := int(p.Bytes[re+1] - p.Bytes[rh])
	if bytes >= peelBytes {
		return 0, &c.Large
	}
	if b.peelTotal+bytes >= peelTotal {
		return 0, &c.Total
	}
	return bytes, nil
}

// peel plans the copy of fr's loop from header h to its last back edge at
// e, fr's blocks blockAt by PC (the file's comment).
func (b *builder) peel(fr *frame, blockAt []*Block, inlined map[int]*frame, h, e int) {
	own := fr
	if fr == b.root {
		own = nil
	}
	in := func(blk *Block) bool {
		return blk.PC >= h && blk.PC <= e && blockAt[blk.PC] == blk && b.roleOf(blk) == 0
	}
	cp := make([]*Block, e-h+1)
	for pc := h; pc <= e; pc++ {
		if o := blockAt[pc]; o != nil {
			c := b.planBlock(pc, b.endOf[o.ID], own, roleCopy)
			c.Kind = o.Kind
			cp[pc-h] = c
		}
	}
	header := blockAt[h]
	for pc := h; pc <= e; pc++ {
		o := blockAt[pc]
		if o == nil {
			continue
		}
		c := cp[pc-h]
		for _, s := range o.Succs {
			switch {
			case s == header:
				// The peeled iteration's back edge, which polls.
				poll := b.planBlock(h, -1, own, rolePoll)
				poll.Kind = BlockPlain
				b.edge(c, poll)
				b.edge(poll, header)
			case in(s):
				b.edge(c, cp[s.PC-h])
			default:
				b.edge(c, s)
			}
		}
		if end := b.endOf[o.ID]; inlined[end] != nil && inlined[end].callBlock == o {
			// Into the callee inlined at its call, planned again for the
			// copy, whose returns go to the copy's block after the call.
			cl := b.cloneFrame(inlined[end], fr)
			cl.callBlock, cl.cont = c, cp[end+1-h]
			if fr.copyInlined == nil {
				fr.copyInlined = map[int]*frame{}
			}
			fr.copyInlined[end] = cl
		}
	}
	// What came into the loop from outside it comes into the copy.
	for pc := h; pc <= e; pc++ {
		o := blockAt[pc]
		if o == nil {
			continue
		}
		c := cp[pc-h]
		keep := o.Preds[:0]
		for _, pr := range o.Preds {
			if in(pr) || b.roleOf(pr) == rolePoll {
				keep = append(keep, pr)
				continue
			}
			for i, s := range pr.Succs {
				if s == o {
					pr.Succs[i] = c
				}
			}
			c.Preds = b.f.appendBlock(c.Preds, pr)
		}
		o.Preds = keep
	}
	if fr == b.root {
		if b.peeled == nil {
			b.peeled = map[int]*Block{}
		}
		b.peeled[h] = cp[0]
	}
}

// cloneFrame is a copy of fr, a callee inlined in a loop peeled in its
// caller's frame parent, for the loop's copy: what planning decided -- the
// callee, its slots, its keep cell, the callees inlined in it, each copied
// so -- with none of the blocks or values its build makes, which the copy
// makes of its own. fr the first of a call of several functions inlined
// at once (frame's poly), each of the others is copied with it, the
// copies a list of their own, which the copy's checks of the call's
// function choose among (planInlined).
func (b *builder) cloneFrame(fr, parent *frame) *frame {
	if fr.poly == nil {
		return b.cloneOne(fr, parent)
	}
	poly := make([]*frame, len(fr.poly))
	for i, x := range fr.poly {
		poly[i] = b.cloneOne(x, parent)
	}
	for _, x := range poly {
		x.poly = poly
	}
	return poly[slices.Index(fr.poly, fr)]
}

// cloneOne is cloneFrame's copy of the one frame fr.
func (b *builder) cloneOne(fr, parent *frame) *frame {
	cl := b.f.newFrame()
	*cl = *fr
	cl.parent = parent
	cl.blockAt, cl.start, cl.cont, cl.callBlock = nil, nil, nil, nil
	cl.call, cl.init, cl.receiver, cl.callee, cl.args, cl.paramArgs = nil, nil, nil, nil, nil, nil
	// A call of several's check of this callee and the function's object
	// it compares, the copy's own (planInlined, inlineWindowCall).
	cl.dispatch, cl.object = nil, nil
	// The site answers its build asks for, each a list and the index of
	// its entries: asked again.
	cl.answers, cl.answerAt = nil, nil
	cl.readCalls = slices.Clone(fr.readCalls)
	cl.copyInlined = nil
	if fr.inlined != nil {
		cl.inlined = make(map[int]*frame, len(fr.inlined))
		for pc, child := range fr.inlined {
			cl.inlined[pc] = b.cloneFrame(child, cl)
		}
	}
	return cl
}

// peeledAt is the block an entry at pc of the root's goes to: the peeled
// iteration's first, for a loop peeled with its header at pc; pc's
// otherwise.
func (b *builder) peeledAt(pc int) *Block {
	if c := b.peeled[pc]; c != nil {
		return c
	}
	return b.blockAt[pc]
}

// keepsApart gives each copy of an instruction its own keep cells, once
// the blocks are filled. Planning takes a call's, a closure's or a
// literal's keep cell by its instruction, and a callee inlined its by its
// frame, so that a peeled loop's copy and the loop write the same cell:
// and a value the copy made, kept in its cell, is live in the loop --
// what a string the copy began appends to -- while the loop's turn writes
// its own value there, read for both since. Each instance of the
// instructions -- a frame's blocks, or its copy's, a callee planned again
// for a copy being a frame of its own -- writes cells of its own: the
// first instance met keeps the numbers planning took, and each other one
// takes a new cell for each it writes, the same for each of its writes of
// one cell, as an instance's writes of one cell are made to share it.
func (b *builder) keepsApart() {
	f := b.f
	n := f.Keeps
	if f.Peel.Loops == 0 || n == 0 {
		return
	}
	// owner is, by cell, one plus the instance that wrote it first; an
	// instance is a frame's number, twice, plus one for its copy.
	owner := f.ints(n)
	frames := map[*frame]int{}
	var fresh map[[2]int]int
	for _, blk := range f.Blocks {
		fr := b.frameAt(blk)
		num, ok := frames[fr]
		if !ok {
			num = len(frames)
			frames[fr] = num
		}
		inst := 2 * num
		if b.roleOf(blk) == roleCopy {
			inst++
		}
		for _, v := range blk.Values {
			if !v.WritesKeepCell() || v.Index < 0 || v.Index >= n {
				continue
			}
			switch o := owner[v.Index]; o {
			case 0:
				owner[v.Index] = inst + 1
			case inst + 1:
			default:
				key := [2]int{inst, v.Index}
				k, ok := fresh[key]
				if !ok {
					if fresh == nil {
						fresh = map[[2]int]int{}
					}
					k = f.Keeps
					f.Keeps++
					fresh[key] = k
				}
				v.Index = k
			}
		}
	}
}
