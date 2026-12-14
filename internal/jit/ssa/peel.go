package ssa

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// Loop peeling.
//
// The builder builds each leaf loop it peels twice: once as the loop's
// first turn, its peeled iteration, then as the loop. The peeled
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
// Which loops (peelable): a leaf loop, with no loop inside it once its
// callees are inlined -- none of its frame's own code, none of a callee
// inlined in it or in that callee's callees, no forEach the root makes a
// loop of -- not resumable (no suspension inside it, which makes a
// generator's loops irreducible), whose header's instruction is not its
// back edge's, entered from outside at its header alone, and of fewer than
// peelSize bytes, its callees' counted in. So a peeled loop's copy holds no
// loop, and no loop is peeled twice, in a copy and in the loop: each leaf
// loop is built at most twice whatever the depth of the callees around
// it, and no total for the compile bounds the copies. The bytes are V8's
// bytecode's, estimated from register instructions (ir.Program's Bytes):
// the loop's own, its header's to its back edge's, and the whole of each
// callee inlined in it. A loop the lowering left entered at its test, not
// at its header, is not peeled: its copy would be the test alone. Code
// compiled for a loop (Func's FrameAt) peels none before its header,
// which it does not build, and its entry at the header goes to the peeled
// iteration. A loop of a callback inlined while the blocks are filled
// (inlineCallback) is not peeled: its blocks are planned then.
//
// A loop exits as any code does: an exit, a throw, a return or a branch
// out of it is an edge of the blocks planned, and Braun's construction
// makes the phis where the copy's and the loop's edges meet, so that no
// exit needs a mark for the peeling to find what leaves the loop.

// peelSize bounds a loop peeled, its callees inlined, in ir.Program's
// Bytes. TurboFan's bound is 1,000 nodes after inlining and typed lowering
// (kMaxPeeledNodes), which in this unit is 3,016 bytes for a loop of
// "s = s + a[(i + k) & 7] * c" statements, the densest in nodes of three
// bodies measured, 3,770 for property reads and 5,630 for arithmetic.
// peelSize is tighter than any of them: loops of 900 to 3,000 bytes,
// peeled, ran no faster on the V8 suite or Octane, and made Gameboy's
// compiles 45% longer, its first run 274 ms to 327.
const peelSize = 900

// PeelCounts are the builder's loop peeling's counts for a Func: the loops
// it peeled and the bytes of their instructions, their callees' counted in
// (peelable's unit), and the loops it did not, by the reason.
type PeelCounts struct {
	Loops, Bytes int
	// Inner is loops with a loop inside them, their own or a callee's;
	// Resumable, loops that suspend; Empty, loops of their back edge
	// alone; Entered, loops entered from outside past their header;
	// Large, loops of peelSize or more; Keeps, frames whose loops a build
	// with its keep cells limited did not peel.
	Inner, Resumable, Empty, Entered, Large, Keeps int
}

// peelLoops peels the leaf loops of fr's code (peelable), its blocks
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
		bytes, why := b.peelable(fr, blockAt, inlined, h, e, next[h])
		if why != nil {
			*why++
			continue
		}
		b.f.Peel.Loops++
		b.f.Peel.Bytes += bytes
		b.peel(fr, blockAt, inlined, h, e)
	}
}

// peelable is the size of fr's loop with its header at h and its last
// back edge at e, the next header after h at next, its callees inlined
// included, and nil if it is to be peeled; or else the count of why not
// (PeelCounts).
func (b *builder) peelable(fr *frame, blockAt []*Block, inlined map[int]*frame, h, e, next int) (int, *int) {
	p, c := fr.p, &b.f.Peel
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
	for pc := h; pc <= e; pc++ {
		if _, ok := b.forEaches[pc]; ok && fr == b.root {
			return 0, &c.Inner
		}
		if callee := inlined[pc]; callee != nil {
			n, loops := calleeBytes(callee)
			if loops {
				return 0, &c.Inner
			}
			bytes += n
		}
	}
	for pc := h + 1; pc <= e; pc++ {
		o := blockAt[pc]
		if o == nil || o.PC != pc {
			continue
		}
		for _, pr := range o.Preds {
			if pr.PC < h || pr.PC > e || blockAt[pr.PC] != pr || b.roleOf(pr) != 0 {
				return 0, &c.Entered
			}
		}
	}
	if bytes >= peelSize {
		return 0, &c.Large
	}
	return bytes, nil
}

// calleeBytes is the size of fr, a callee inlined -- with, at a call of
// several functions inlined at once, each of the others (frame's poly),
// every one a branch of the call's code -- and of the callees inlined in
// them, in ir.Program's Bytes, and whether any of them has a loop; one
// without the sizes counts as peelSize.
func calleeBytes(fr *frame) (int, bool) {
	n := 0
	for _, x := range fr.frames() {
		if looping(x.p) {
			return 0, true
		}
		if len(x.p.Bytes) != 0 {
			n += int(x.p.Bytes[len(x.p.Bytes)-1])
		} else {
			n += peelSize
		}
		for _, child := range x.inlined {
			m, loops := calleeBytes(child)
			if loops {
				return 0, true
			}
			n += m
		}
	}
	return n, false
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
	cp := b.f.blockList(e - h + 1)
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
				fr.copyInlined = b.allocFrameMap()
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
			b.peeled = b.allocPeeledMap()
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
	// The site answers its build asks for: those of the frame it copies,
	// the same code's of the same feedback, whichever turn asks first; a
	// copy of a copy's, the first frame's.
	cl.answers, cl.answerAt = nil, nil
	if cl.answerOwner == nil {
		cl.answerOwner = fr
	}
	// The literals its code makes: those of the frame it copies, whose
	// list both share once it has one (literal).
	if cl.literalOwner == nil && fr.literals != nil {
		cl.literalOwner, cl.literals = fr, nil
	}
	cl.readCalls = slices.Clone(fr.readCalls)
	cl.copyInlined = nil
	if fr.inlined != nil {
		cl.inlined = b.allocFrameMap()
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
	// The frames' numbers, and the cells given to an instance in place of
	// one another wrote first: in lists while they are short, as they
	// are in most functions, else in maps, so that a function of many
	// frames or cells takes no time quadratic in them.
	var framesBuf [16]*frame
	frames := framesBuf[:0]
	var frameNum map[*frame]int
	type freshKeep struct {
		_         [0]func()
		inst, old int
		k         int
	}
	var freshBuf [16]freshKeep
	fresh := freshBuf[:0]
	var freshOf map[[2]int]int
	var lastFr *frame
	lastNum := -1
	for _, blk := range f.Blocks {
		fr := b.frameAt(blk)
		num := -1
		switch {
		case fr == lastFr && lastNum >= 0:
			num = lastNum
		case frameNum != nil:
			if k, ok := frameNum[fr]; ok {
				num = k
			}
		default:
			for i, existing := range frames {
				if existing == fr {
					num = i
					break
				}
			}
		}
		if num < 0 {
			num = len(frames)
			frames = append(frames, fr)
			if frameNum != nil {
				frameNum[fr] = num
			} else if len(frames) > len(framesBuf) {
				frameNum = make(map[*frame]int, 2*len(frames))
				for i, x := range frames {
					frameNum[x] = i
				}
			}
		}
		lastFr, lastNum = fr, num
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
				k := -1
				if freshOf != nil {
					if x, ok := freshOf[[2]int{inst, v.Index}]; ok {
						k = x
					}
				} else {
					for _, fk := range fresh {
						if fk.inst == inst && fk.old == v.Index {
							k = fk.k
							break
						}
					}
				}
				if k < 0 {
					k = f.Keeps
					f.Keeps++
					fresh = append(fresh, freshKeep{inst: inst, old: v.Index, k: k})
					if freshOf != nil {
						freshOf[[2]int{inst, v.Index}] = k
					} else if len(fresh) > len(freshBuf) {
						freshOf = make(map[[2]int]int, 2*len(fresh))
						for _, fk := range fresh {
							freshOf[[2]int{fk.inst, fk.old}] = fk.k
						}
					}
				}
				v.Index = k
			}
		}
	}
}

// peelForEach peels the loop forEachCall makes at blk, cont the block
// after it, of the callback inlined in fr, as TurboFan peels
// the innermost loops once their calls are inlined: the loop's first turn,
// at index from where it is below n, the length, is filled before the loop
// (turn), the callback's frame planned again for it (cloneFrame), and goes
// on at the loop's header, whose phis meet the turn's values and the loop's; an
// empty loop goes to cont. Each check and load the callback makes of a
// value defined before the loop -- a captured binding's, read once and
// unboxed at every element -- the peeled turn's dominates, and Optimize's
// rounds take it out of the loop's turns (its repeated), as they do a
// peeled leaf loop's (the file's comment). The turn is the loop's own: an
// exit in it writes the loop's slots at its index, and Go goes on from
// there, as from any turn's. A callback with a loop in it, which makes the
// loop no leaf, or of peelSize bytes or more with the callees inlined in
// it, is not peeled, nor one in a build with its keep cells limited
// (keepsApart).
func (b *builder) peelForEach(blk, cont *Block, fr *frame, from, n *Value, turn func(*Block, *Value, *frame) *Block) {
	f, c := b.f, &b.f.Peel
	if f.KeepLimit > 0 {
		c.Keeps++
		return
	}
	bytes, loops := calleeBytes(fr)
	switch {
	case loops:
		c.Inner++
		return
	case bytes >= peelSize:
		c.Large++
		return
	}
	// blk goes to check, which goes to the turn, first, or to cont; the
	// turn ends as blk did, at head.
	check, first := b.blockAfter(blk), b.blockAfter(blk)
	b.placeAfter(blk, []*Block{check, first}, first)
	blk.Kind, blk.Control, blk.State, blk.ExitKind = BlockPlain, nil, nil, 0
	blk.Succs = []*Block{check}
	check.Kind, check.Succs, check.Preds, check.Backedge = BlockIf, []*Block{first, cont}, []*Block{blk}, []bool{false}
	first.Preds, first.Backedge = []*Block{check}, []bool{false}
	cont.Preds, cont.Backedge = append(cont.Preds, check), append(cont.Backedge, false)
	b.seal(check)
	b.seal(first)
	b.splits = append(b.splits, check, first)
	more := f.newValue(check, OpCmpF64, Bool, from, n)
	more.Aux = int(ir.Lt)
	check.Control = more
	more.Uses++
	turn(first, from, b.cloneFrame(fr, fr.parent))
	c.Loops++
	c.Bytes += bytes
}
