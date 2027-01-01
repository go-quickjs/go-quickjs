package ssa

import (
	"slices"
	"strconv"
	"strings"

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
// Which of them are built peeled (decidePeel): a loop peelable takes is
// planned peeled, and chosen for once its own blocks are built. translate
// fills the loop's blocks before its copy's, which it meets first, the
// header unsealed while the copy's back edges into it are not filled, and
// looks in the blocks the loop's every turn runs -- those that dominate
// each of its back edges -- for a guard that reads no memory, of one
// operand invariant in the loop: a value defined outside it, a phi of the
// header's whose slot every back edge leaves as it found it, a hoistable
// operation of those, or, where no value of the loop kills what it reads
// (loopWrites), a load of a cell of those -- a global binding's, a
// captured one's, a property's -- which load elimination finds again in
// the copy, as a loop's Math.min finds Math and its min; or a property
// operation's check of the shapes of such an object, which the loop
// kills nothing of (shapeGuard), as a loop's this.at(i) checks this and
// its prototype. What a loop kills is what load elimination's walk takes
// it to kill, by the walk's own account (facts.go's cellKills): a store
// to an object's property of one shape kills that shape's cell, not a
// method's on a prototype. Not a constant's, nor a boxed number's
// unboxing, which Optimize folds (foldsAlone), nor one a guard of the
// same value on every way to the loop already makes, which Optimize's
// repeated takes out of the loop peeled or not; nor the guard that an
// object made before the loop is one (madeBefore), which its allocation
// answers. Of what is loaded of that object its allocation says nothing:
// a guard of a literal's method is one the copy takes out, the function
// loaded at every turn otherwise checked at every turn -- but where the
// method is a prototype's and the object is left unmade (holderStays),
// whose load stays in the loop with its guards either way. A value an
// outer loop's
// header carries, a phi made while that header waits for its back edges,
// is judged as the value on the way into that loop where no instruction
// of it may write the phi's slot (beforeLoops): a constant there, or an
// object made before it, is one Optimize folds, or escape analysis makes
// known, once the header is sealed and the phi found to be that value
// alone. With one, the
// copy is built; with none, it is dropped before any of its blocks is
// filled (unpeel), the edges from outside the loop going to its header
// again, and the loop is built as one never planned peeled. LICM hoists
// the rest of what is invariant -- arithmetic, and the loads load
// elimination leaves -- so a copy with no guard to take out buys nothing
// and costs a build of the body over again.
// The builder decides on what it knows as it builds, not on what Optimize
// learns after, and differs from a build of every loop peeled against one
// of none (Func's PeelGuards) where only Optimize knows: an objectof of an
// object made before the loop, which escape analysis makes free either
// way; a value an outer loop carries that becomes a constant or such an
// object only once Optimize folds what the loop writes of it; a kind a
// guard proves past a loop before this one or of a value the builder does
// not find to be the same; a guard that reads memory, or of a value read from it, which
// load elimination makes invariant; a guard in a callee inlined of a value
// passed to it. TestJITPeelsWhereAGuardLeaves holds the choice to that
// truth, those differences listed by cause.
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
	// Large, loops of peelSize or more; Unguarded, loops planned
	// peeled whose own blocks, filled, had no guard of a value defined
	// outside them on every turn (decidePeel), which a copy would take
	// out of the loop, and whose copy was dropped.
	Inner, Resumable, Empty, Entered, Large, Unguarded int
}

// PeelMode says which loops a build peels: a test's switch, its
// workspace's (Workspace's Peel).
type PeelMode uint8

const (
	// PeelPlanned peels the loops peelable takes.
	PeelPlanned PeelMode = iota
	// PeelNone peels no loop.
	PeelNone
	// PeelAll peels every loop peelable takes, those with no guard of a
	// value defined outside them too, and records what the builder found
	// of each (Func's PeelVerdicts).
	PeelAll
)

// PeelVerdict is what the builder found of a loop a build peeled with
// PeelAll, once the loop's own blocks were filled (decidePeel): its
// header, the block at PC; whether a guard of a value defined outside the
// loop is on its every turn, and that guard's op and site, and its
// operand's op; Before, the op of what the operand is before the loop and
// the loops around it (beforeLoops); Repeats, whether a block every way to
// the loop comes through has a guard it repeats, past where the builder
// looks (guardedFrom); and Proved, whether one has a guard of another op of
// the same value, which may prove its kind: a test says by them why a loop
// was peeled for nothing. Not comparable: no equality function of it is linked
// into a program that never compares one.
type PeelVerdict struct {
	_       [0]func()
	Header  *Block
	PC      int
	Guard   bool
	Op, Arg Op
	Site    int
	Before  Op
	Repeats bool
	Proved  bool
}

// peelLoops peels the leaf loops of fr's code (peelable), its blocks
// blockAt by PC and its callees inlined (by the PC of their call), once
// its blocks and their edges are planned, before those callees are: a
// callee inlined in a loop's copy is planned again (fr's copyInlined).
func (b *builder) peelLoops(fr *frame, blockAt []*Block, inlined map[int]*frame) {
	p := fr.p
	if p.Bytes == nil || b.translating || len(p.Maps) != len(p.Code) || b.f.ws != nil && b.f.ws.Peel == PeelNone {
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
		b.peel(fr, blockAt, inlined, h, e, bytes)
	}
}

// peelable is the size of fr's loop with its header at h and its last
// back edge at e, the next header after h at next, its callees inlined
// included, and nil if it is to be planned peeled; or else the count of
// why not (PeelCounts).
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

// Loop is the loop v is of (PeelGuards' key).
func (v PeelVerdict) Loop() PeelLoop {
	return PeelLoop{PC: v.Header.PC, Inline: inlineKey(v.Header.Header)}
}

// PeelLoop names a loop of a Func's: its header's PC and, for a loop of a
// callee inlined, the PCs of the calls it is inlined at, outermost first.
type PeelLoop struct {
	PC     int
	Inline string
}

// PeelGuard names a guard: its op and the operation it guards, by its PC in
// the function it is of (siteOf) and the calls that is inlined at (PeelLoop's
// Inline).
type PeelGuard struct {
	Op     Op
	Site   int
	Inline string
}

// PeelGuards are a loop's guards whose first operand is defined outside
// it, or is a load of a cell of operands defined outside it (loadsAgain)
// in a loop that kills nothing of it (loopWrites), counted by loop and
// guard: those a peeled iteration may take out of
// the loop, by Optimize's repeated -- the ones of one operand that read no
// memory -- or by what load elimination and LICM make of the rest. What
// peeling a loop takes out is what a build of the loop has that a build
// of it peeled does not; a test holds decidePeel to it. A list, not a map
// keyed by them, so that no comparison of the keys is linked into a
// program that never asks.
func (f *Func) PeelGuards() []PeelGuardCount {
	dom := dominators(f)
	var lf loopForest
	lf.build(f, dom)
	// By loop: what it, and the loops inside it, kill of what loads read
	// (loopKills).
	writes := make([]loopKills, len(lf.header))
	for _, blk := range f.Blocks {
		if l := lf.loopOf(blk.ID); l >= 0 {
			for _, v := range blk.Values {
				for k := l; k >= 0; k = int(lf.parent[k]) - 1 {
					writes[k].add(v)
				}
			}
		}
	}
	var out []PeelGuardCount
	for l, hid := range lf.header {
		h := f.Blocks[hid]
		key := PeelLoop{PC: h.PC, Inline: inlineKey(h.Header)}
		// outside reports whether x is defined outside loop l.
		outside := func(x *Value) bool {
			return x.Block == nil || lf.loopOf(x.Block.ID) < 0 || !inLoop(&lf, x.Block.ID, l)
		}
		for _, blk := range f.Blocks {
			if lf.loopOf(blk.ID) != l {
				continue
			}
		values:
			for _, v := range blk.Values {
				if len(v.Args) == 0 || !v.Op.isGuard() || v.State == nil {
					continue
				}
				if v.Op == OpObjectOf && constantObject(v.Args[0]) != 0 {
					// It checks nothing: a constant global's object.
					continue
				}
				if v.Op == OpPropWrite && v.Upvalue {
					// Nor does a captured binding's write, of its cell: whether
					// that is found before the loop is up to the registers left
					// (hoistCells).
					continue
				}
				// A guard of a value from outside the loop, or of a load
				// in it of a cell of such, which load elimination finds
				// again before the loop where the loop kills nothing of it.
				a := v.Args[0]
				if constantObject(a) != 0 {
					a = guarded(a)
				}
				if !outside(a) {
					if !loadsAgain(a) || writes[l].kill(a) {
						continue
					}
					if c := a.Args[0]; !outside(c) {
						for _, x := range c.Args {
							if !outside(x) {
								continue values
							}
						}
					}
				}
				g := PeelGuard{Op: v.Op, Site: siteOf(v.State), Inline: inlineKey(v.State)}
				for i := range out {
					if c := &out[i]; c.Loop.PC == key.PC && c.Loop.Inline == key.Inline &&
						c.Guard.Op == g.Op && c.Guard.Site == g.Site && c.Guard.Inline == g.Inline {
						out[i].N++
						if v.Known {
							out[i].Known++
						}
						continue values
					}
				}
				c := PeelGuardCount{Loop: key, Guard: g, N: 1}
				if v.Known {
					c.Known = 1
				}
				out = append(out, c)
			}
		}
	}
	return out
}

// PeelGuardCount is PeelGuards' count of Guard in Loop, and of those
// known to hold (Value's Known), which check nothing: what is left of one
// finds a property's cell or an object's pointer.
type PeelGuardCount struct {
	_     [0]func()
	Loop  PeelLoop
	Guard PeelGuard
	N     int
	Known int
}

// inLoop reports whether block id is in loop l's body, an inner loop's
// included.
func inLoop(lf *loopForest, id, l int) bool {
	for k := lf.loopOf(id); k >= 0; k = int(lf.parent[k]) - 1 {
		if k == l {
			return true
		}
	}
	return false
}

// inlineKey is the calls s's frame is inlined at, outermost first (PeelLoop's
// Inline): the function's own, where s is at it, then each inlined callee's
// but the innermost, whose place is siteOf's. Two calls of one function
// inlined in one caller differ in them alone.
func inlineKey(s *FrameState) string {
	if s == nil || s.Inline == nil {
		return ""
	}
	var pcs []string
	for in := s.Inline.Parent; in != nil; in = in.Parent {
		pcs = append(pcs, strconv.Itoa(in.Site)+"/"+strconv.Itoa(int(in.PC)))
	}
	pcs = append(pcs, strconv.Itoa(s.Site)+"/"+strconv.Itoa(int(s.PC)))
	slices.Reverse(pcs)
	return strings.Join(pcs, ",")
}

// siteOf is the PC of the operation s is of, in its own frame's program.
func siteOf(s *FrameState) int {
	if s.Inline != nil {
		return s.Inline.Site
	}
	return s.Site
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
func (b *builder) peel(fr *frame, blockAt []*Block, inlined map[int]*frame, h, e, bytes int) {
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
	if b.peels == nil {
		// The compile's scratch's, given back by scratchUsed.
		b.peels = b.f.scr().peels[:0]
	}
	b.peels = append(b.peels, peeledLoop{header: header, first: cp[0], fr: fr, pc: h, end: e, bytes: bytes})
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
// it, is not peeled.
func (b *builder) peelForEach(blk, cont *Block, fr *frame, from, n *Value, turn func(*Block, *Value, *frame) *Block) {
	f, c := b.f, &b.f.Peel
	if f.ws != nil && f.ws.Peel == PeelNone {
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

// peeledLoop is a loop planned peeled (peel): its header, its copy's
// first block, which every edge from outside the loop goes to, its frame,
// the PCs of its header and of its last back edge in that frame, and its
// bytes (PeelCounts' Bytes).
type peeledLoop struct {
	header, first  *Block
	fr             *frame
	pc, end, bytes int
	// blocks are the loop's own, those split from them as they are
	// filled among them.
	blocks []*Block
}

// The blocks of the loops planned peeled, by block ID: in a loop's own
// blocks (peelIn), the first of its copy (peelFirst), each one past the
// loop's index in builder's peels; dropped, a copy's blocks dropped.
func growInt32At(t []int32, id int) []int32 {
	for len(t) <= id {
		t = append(t, 0)
	}
	return t
}

// peelRegions marks, before the blocks are filled, each loop planned
// peeled's own blocks -- its header and those that reach one of its back
// edges without passing it, the callees inlined in it among them -- and
// its copy's first block, which translate meets before them: there it
// fills the loop's blocks first (decidePeel).
func (b *builder) peelRegions(seen []bool) {
	if len(b.peels) == 0 {
		return
	}
	// The tables, the compile's scratch's, given back by scratchUsed.
	sc := b.f.scr()
	b.peelIn, b.peelFirst, b.peelPos, b.peelIdom = sc.peelIn[:0], sc.peelFirst[:0], sc.peelPos[:0], sc.peelIdom[:0]
	b.peelOrder, b.peelWork, b.peelLatches = sc.peelOrder[:0], sc.peelWork[:0], sc.peelLatches[:0]
	b.peelStack, b.peelKeys, b.peelOuter = sc.peelStack[:0], sc.peelKeys[:0], sc.peelOuter[:0]
	b.peelDom, b.peelSeen, b.peelStamp = sc.peelDom[:0], sc.peelSeen[:0], 0
	work := b.peelWork
	for k := range b.peels {
		pl := &b.peels[k]
		h := pl.header
		mark := int32(k + 1)
		// A copy none of whose back edges is reached -- every turn of it
		// leaves -- leaves the header sealed by its own blocks alone, as
		// it is filled, or reached by none: the loop is not chosen for,
		// its copy kept.
		polled := false
		for _, p := range h.Preds {
			polled = polled || b.roleOf(p) == rolePoll && p.ID < len(seen) && seen[p.ID]
		}
		if !polled || !seen[h.ID] {
			continue
		}
		b.peelIn = growInt32At(b.peelIn, h.ID)
		b.peelIn[h.ID] = mark
		pl.blocks = b.f.appendBlock(pl.blocks[:0], h)
		b.peelFirst = growInt32At(b.peelFirst, pl.first.ID)
		b.peelFirst[pl.first.ID] = mark
		work = work[:0]
		for _, p := range h.Preds {
			if b.roleOf(p) != rolePoll {
				work = append(work, p)
			}
		}
		for len(work) > 0 {
			x := work[len(work)-1]
			work = work[:len(work)-1]
			b.peelIn = growInt32At(b.peelIn, x.ID)
			if b.peelIn[x.ID] == mark {
				continue
			}
			b.peelIn[x.ID] = mark
			pl.blocks = b.f.appendBlock(pl.blocks, x)
			work = append(work, x.Preds...)
		}
	}
	b.peelWork = work[:0]
}

// asksFirst reports whether blk is of the peeled iteration of the loop a test
// has ask what it knows (Workspace's AskFirst), the callees inlined in it
// among it.
func (b *builder) asksFirst(blk *Block) bool {
	pl := b.askFirst
	for fr := b.frameAt(blk); fr != pl.fr; fr = fr.parent {
		if blk = fr.callBlock; blk == nil {
			return false
		}
	}
	return b.roleOf(blk) == roleCopy && blk.PC >= pl.pc && blk.PC <= pl.end
}

// peelOf is one past the index of the loop planned peeled whose own
// blocks blk is of, or 0.
func (b *builder) peelOf(blk *Block) int32 {
	if blk.ID < len(b.peelIn) {
		return b.peelIn[blk.ID]
	}
	return 0
}

// peelDropped reports whether blk is of a copy dropped (unpeel), or is
// reached by no edge (reached).
func (b *builder) peelDropped(blk *Block) bool {
	return blk.ID < len(b.dropped) && b.dropped[blk.ID]
}

// decidePeel fills the own blocks of the loop planned peeled whose copy
// starts at first, of the blocks still to fill, rest, in their order,
// before any of its copy's: its header unsealed, as the copy's back
// edges into it are not filled. It then looks for a guard on the loop's
// every turn of a value defined outside it (peelGuard), which the copy's
// guard would replace (Optimize's repeated), and where there is none it
// drops the copy (unpeel), the loop then built as if never peeled. So
// the choice is made of the loop's own SSA, not of its instructions,
// which say nothing of what is known of a value before the loop.
func (b *builder) decidePeel(k int, rest []*Block) {
	pl := &b.peels[k]
	mark := int32(k + 1)
	for _, blk := range rest {
		if b.peelOf(blk) == mark && !b.filled[blk.ID] && !b.peelDropped(blk) && b.reached(blk) {
			b.fillOne(blk)
			b.splits = b.splits[:0]
		}
	}
	// The loop's blocks, those split as they were filled among them; some
	// filled before its copy was met, where an entry goes to its header.
	blocks := pl.blocks
	g, before, repeats, proved := b.peelGuard(pl.header, pl.first, mark, blocks)
	if w := b.f.ws; w != nil && w.Peel == PeelAll {
		v := PeelVerdict{Header: pl.header, PC: pl.pc, Guard: g != nil}
		if g != nil {
			v.Op, v.Arg, v.Site = g.Op, g.Args[0].Op, siteOf(g.State)
			v.Before, v.Repeats, v.Proved = before.Op, repeats, proved
		}
		b.f.PeelVerdicts = append(b.f.PeelVerdicts, v)
		if w.AskFirst != nil && v.Loop() == *w.AskFirst {
			b.askFirst = pl
		}
		return
	}
	if g == nil {
		b.unpeel(pl)
	}
}

// peelGuard is a guard of the loop with header h, its own blocks blocks
// (those marked mark), on its every turn -- of a block that dominates
// each of its back edges -- of one operand, invariant in the loop, that
// reads no memory, or nil: one Optimize's repeated replaces by the
// copy's, which dominates it, as it merges guards of one operand alone;
// or a check of an invariant object's shapes the loop kills nothing of
// (shapeGuard), which the walk finds made in the copy. before is what the
// operand is before the loop and the loops around it, and repeats and
// proved are repeatsBefore's answers, for a verdict (PeelVerdict).
func (b *builder) peelGuard(h, first *Block, mark int32, blocks []*Block) (g, before *Value, repeats, proved bool) {
	// The loop's blocks in reverse post-order from its header, and each
	// one's immediate dominator, by its position (Cooper, Harvey and
	// Kennedy's iteration).
	pos := b.peelPos[:0]
	for _, blk := range blocks {
		pos = growInt32At(pos, blk.ID)
		pos[blk.ID] = 0
	}
	// A depth-first walk from the header, each block on the stack with
	// the next of its successors to look at.
	order := b.peelOrder[:0]
	stack, next := b.peelWork[:0], b.peelStack[:0]
	pos[h.ID] = -1
	stack, next = append(stack, h), append(next, 0)
	for len(stack) > 0 {
		x, i := stack[len(stack)-1], next[len(next)-1]
		if int(i) == len(x.Succs) {
			order = append(order, x)
			stack, next = stack[:len(stack)-1], next[:len(next)-1]
			continue
		}
		next[len(next)-1]++
		if s := x.Succs[i]; s.ID < len(pos) && pos[s.ID] == 0 && b.peelOf(s) == mark && s != h {
			pos[s.ID] = -1
			stack, next = append(stack, s), append(next, 0)
		}
	}
	b.peelWork, b.peelStack = stack[:0], next[:0]
	slices.Reverse(order)
	for i, x := range order {
		pos[x.ID] = int32(i + 1)
	}
	idom := b.peelIdom[:0]
	for range order {
		idom = append(idom, -1)
	}
	idom[0] = 0
	intersect := func(a, c int32) int32 {
		for a != c {
			for a > c {
				a = idom[a]
			}
			for c > a {
				c = idom[c]
			}
		}
		return a
	}
	for changed := true; changed; {
		changed = false
		for i := 1; i < len(order); i++ {
			d := int32(-1)
			for _, p := range order[i].Preds {
				if p.ID >= len(pos) || pos[p.ID] <= 0 || b.peelOf(p) != mark {
					continue
				}
				q := pos[p.ID] - 1
				if idom[q] < 0 {
					continue
				}
				if d < 0 {
					d = q
				} else {
					d = intersect(d, q)
				}
			}
			if d >= 0 && idom[i] != d {
				idom[i], changed = d, true
			}
		}
	}
	// The common dominator of the back edges; the blocks every turn runs
	// are its dominators.
	last := int32(-1)
	latches := b.peelLatches[:0]
	for _, p := range h.Preds {
		if b.roleOf(p) == rolePoll || p.ID >= len(pos) || pos[p.ID] <= 0 {
			continue
		}
		latches = append(latches, p)
		if q := pos[p.ID] - 1; last < 0 {
			last = q
		} else {
			last = intersect(last, q)
		}
	}
	b.peelPos, b.peelOrder, b.peelIdom, b.peelLatches = pos, order, idom, latches
	if last < 0 {
		return nil, nil, false, false
	}
	// An entry inside the loop -- a call's resume entry, a handler's --
	// comes to the header past the copy, which then dominates none of the
	// loop's blocks: no guard of them leaves with the copy's. But for the
	// resume entry after an object or array escape analysis may leave
	// unmade, which it drops with the object (escaper's syncEntries): the
	// copy then dominates the loop, as it does where the construction is
	// no call at all.
	for i := 1; i < len(order); i++ {
		for _, p := range order[i].Preds {
			if p.ID >= len(pos) || pos[p.ID] <= 0 || b.peelOf(p) != mark {
				if b.resumeOfTake(p, blocks) {
					continue
				}
				return nil, nil, false, false
			}
		}
	}
	// peekVar's memo, the compile's scratch's, cleared at the build's end
	// (scratchUsed).
	sc := b.f.scr()
	if sc.peelMemo == nil {
		sc.peelMemo = map[*Block]*Value{}
	}
	memo := sc.peelMemo
	q := peelInvariant{b: b, h: h, first: first, mark: mark, latches: latches, blocks: blocks, memo: memo}
	for i := last; ; i = idom[i] {
		for _, v := range order[i].Values {
			if q.made = false; q.shapeGuard(v) {
				return v, q.valueBefore(v.Args[0]), false, false
			}
			if a := b.takeChecked(v); a != nil {
				// A take escape analysis may leave unmade, which then
				// checks its constructor (escaper's take): of an
				// invariant constructor, a guard the copy's takes out.
				q.made = false
				if !constantValue(a) && constantObject(a) == 0 && q.invariant(a, 4) && !q.made && (q.outside == nil || !constantValue(q.before)) {
					return v, q.valueBefore(a), false, false
				}
				continue
			}
			if len(v.Args) != 1 || v.Known || v.State == nil || !v.Op.isGuard() || v.Op.readsMemory() {
				continue
			}
			if v.Op == OpCursorOf {
				// The loop's cursor's, which Optimize moves onto the edges
				// into the loop (entryGuards): no copy is made for it.
				continue
			}
			// Not an object made before the loop found to be one
			// (madeBefore), which its allocation answers, peeled or not:
			// any other guard of it is a guard still, and so is every
			// guard of what is loaded of it, whose kind its allocation
			// says nothing of, but of a load that stays in the loop with
			// its guards, peeled or not (holderStays); nor of a constant
			// or a number boxed before the loops around it (beforeLoops),
			// which Optimize folds.
			q.made = false
			if a := v.Args[0]; !constantValue(a) && !foldsAlone(v, a) && q.invariant(a, 4) &&
				(!q.made || q.before != nil && v.Op != OpObjectOf) &&
				(q.outside == nil || !constantValue(q.before) && !q.foldsBefore(v) && !q.guardedBefore(v, q.outside, q.before, q.beforeAt)) &&
				!q.loadGuardedBefore(v, a) {
				g, before = v, q.valueBefore(a)
				if b.f.ws != nil && b.f.ws.Peel == PeelAll {
					repeats, proved = q.repeatsBefore(v, a)
				}
				return g, before, repeats, proved
			}
		}
		if i == 0 {
			break
		}
	}
	return nil, nil, false, false
}

// peelInvariant is peelGuard's question of a guard's operand: whether it
// is invariant in the loop with header h, its own blocks marked mark, its
// copy starting at first, its back edges' blocks latches. outside is, for
// the last operand asked of, the value it is before the loop, where that
// is found: a slot's at the copy's one predecessor, for a phi of the
// header's; before is outside as the loops around the loop leave it
// (setOutside), beforeAt where it is found, the block before the
// outermost of their headers it was found past, and made whether before
// is an object made before the loop (madeBefore). blocks are the loop's own; writes is what their
// values may write of what a load reads (loopWrites), once asked (asked).
type peelInvariant struct {
	b        *builder
	h, first *Block
	mark     int32
	latches  []*Block
	blocks   []*Block
	memo     map[*Block]*Value
	outside  *Value
	before   *Value
	beforeAt *Block
	made     bool
	writes   loopKills
	asked    bool
}

// valueBefore is what a, the last operand asked of, is before the loop and
// the loops around it, a itself where that is not found.
func (q *peelInvariant) valueBefore(a *Value) *Value {
	switch {
	case q.before != nil:
		return q.before
	case q.outside != nil:
		return q.outside
	}
	return a
}

// repeatsBefore reports whether a guard g repeats, of its operand a, or of
// what that is before the loops, or of the same value found again
// (sameBefore, readAgain), is in a block every way to the loop comes
// through, past the loops and the writes before it at which guardedFrom's
// and eachBefore's looks back end; and whether a guard of another op of the
// same value is (proved): for a build of a test's (PeelAll) alone.
func (q *peelInvariant) repeatsBefore(g, a *Value) (repeats, proved bool) {
	if len(q.first.Preds) != 1 {
		return false, false
	}
	before := q.valueBefore(a)
	for x := q.first.Preds[0]; x != nil; x = q.b.dominatorOf(x) {
		if q.guardsOf(g, a, before, x) {
			return true, proved
		}
		for _, v := range x.Values {
			if len(v.Args) == 0 || !v.Op.isGuard() {
				continue
			}
			if y := v.Args[0]; y != before && !q.sameBefore(a, y, 8) && !q.readAgain(before, y) {
				continue
			}
			if v.Op == g.Op && v.Const == g.Const && v.Index == g.Index && v.Type == g.Type {
				return true, proved
			}
			proved = true
		}
	}
	return false, proved
}

// readAgain reports whether y is x's cell read again before the loop, both
// loads (loadsAgain), with nothing between them that writes the cell or
// what finds it: load elimination has y be x, and a guard of y is one of x,
// whatever writes the cell after y. It looks back from y to x through
// blocks of one way in, and says no at a join.
func (q *peelInvariant) readAgain(x, y *Value) bool {
	if !loadsAgain(x) || !loadsAgain(y) || !q.sameBefore(x, y, 8) {
		return false
	}
	var loadsBuf [8]*Value
	loads := loadsOf(y, loadsBuf[:0], 8)
	var keys [4][2]uint64
	var one loopKills
	past := false
	for b := y.Block; ; b = b.Preds[0] {
		for i := len(b.Values) - 1; i >= 0; i-- {
			v := b.Values[i]
			if !past {
				past = v == y
				continue
			}
			if v == x {
				return true
			}
			one.fixed, one.keyed, one.elements = 0, keys[:0], false
			one.add(v)
			if slices.ContainsFunc(loads, one.kill) {
				return false
			}
		}
		if len(b.Preds) != 1 {
			return false
		}
	}
}

// setOutside records x as the last operand's value before the loop, or
// nil for none (peelInvariant's outside), and what it is before the
// loops around the loop (before).
func (q *peelInvariant) setOutside(x *Value) {
	q.outside, q.before, q.beforeAt = x, nil, nil
	if x != nil {
		q.before, q.beforeAt = q.b.beforeLoops(x, q.h, q.memo)
		q.made = q.made || madeBefore(q.before)
	}
}

// foldsBefore reports whether Optimize folds the guard g of before, the
// last operand's value before the loops around the loop, by what it is
// (foldsSeen), each phi it is made of as those loops leave it
// (beforeLoops).
func (q *peelInvariant) foldsBefore(g *Value) bool {
	return foldsSeen(g, q.before, func(x *Value) *Value {
		budget := 32
		y, _ := q.b.seeBefore(x, q.h, q.memo, 3, &budget)
		return y
	})
}

// invariant reports whether a is invariant in q's loop: defined outside
// it, a phi of its header whose slot every back edge leaves as it found
// it, or, to depth, a hoistable value of such operands, or a load of a
// cell of such operands in a loop that writes nothing of it (loadsAgain,
// loopWrites): load elimination finds the load in the loop again in the
// copy's, which dominates it, and the guard of it goes with it.
func (q *peelInvariant) invariant(a *Value, depth int) bool {
	b := q.b
	if a.Block == nil || b.peelOf(a.Block) != q.mark {
		q.setOutside(a)
		return true
	}
	if a.Op == OpPhi && a.Block == q.h {
		slot, ok := -1, false
		for _, sp := range b.incomplete[q.h.ID] {
			if sp.phi == a {
				slot, ok = sp.slot, true
				break
			}
		}
		if !ok {
			return false
		}
		for _, l := range q.latches {
			clear(q.memo)
			if b.peekVar(slot, l, q.h, q.memo) != a {
				return false
			}
		}
		q.setOutside(nil)
		if len(q.first.Preds) == 1 {
			clear(q.memo)
			q.setOutside(b.peekVar(slot, q.first.Preds[0], nil, q.memo))
		}
		return true
	}
	if len(a.Args) == 1 && a.State != nil && a.Op.isGuard() && !a.Op.readsMemory() && !a.Known {
		// A guard of one operand, such as an objectof of a load: of an
		// invariant one, the copy's, which dominates it, is the value
		// Optimize's repeated finds in its place. It takes no depth: it
		// has one operand, and an object's property is two values on.
		if !q.invariant(a.Args[0], depth) {
			return false
		}
		q.setOutside(nil)
		return true
	}
	if depth > 0 && hoistable(a) {
		for _, x := range a.Args {
			if !q.invariant(x, depth-1) {
				return false
			}
		}
		q.setOutside(nil)
		q.made = false
		return true
	}
	if depth > 0 && loadsAgain(a) {
		if q.kills().kill(a) {
			return false
		}
		for _, x := range a.Args[0].Args {
			if !q.invariant(x, depth-1) {
				return false
			}
		}
		stays := q.made && q.holderStays(a.Args[0])
		q.setOutside(nil)
		q.made = stays
		return true
	}
	return false
}

// kills is what the loop's own blocks kill (loopWrites), found when first
// asked.
func (q *peelInvariant) kills() *loopKills {
	if !q.asked {
		q.writes.keyed = q.b.peelKeys[:0]
		loopWrites(&q.writes, q.blocks)
		q.b.peelKeys, q.asked = q.writes.keyed[:0], true
	}
	return &q.writes
}

// shapeGuard reports whether v is a check of its object's shape that
// leaves the loop with its copy: a property's cell (OpPropCell) of one
// shape, with holders or of cases (checksShape, readsHolders, readsCases),
// a guard that reads memory, of an object invariant in the loop, whose
// shapes and cell the loop kills nothing of (cellReads, loopKills), that
// no operation before the loop already checks (shapeCheckedBefore), of an
// object not made before the loop (madeBefore), whose shape the walk
// knows from the additions that made it, or escape analysis from the
// allocation. In the copy the walk (facts.go's property, holderRead,
// casesRead) finds the object of its shape and the cell, which the loop's
// operation is then (k.subst), as the loop's header keeps what the loop
// does not kill. A read (OpPropRead) of such an object checks nothing
// then (Known) but still reads, but for a number the copy read: no guard
// leaves with it.
func (q *peelInvariant) shapeGuard(v *Value) bool {
	if v.Op != OpPropCell || len(v.Args) == 0 || v.Known || v.State == nil ||
		!checksShape(v) && !readsHolders(v) && !readsCases(v) {
		return false
	}
	obj := guarded(v.Args[0])
	if !q.invariant(obj, 4) || q.made {
		return false
	}
	return !q.kills().reads(v) && !q.shapeCheckedBefore(v, q.outside)
}

// madeBefore reports whether o is an object escape analysis takes up --
// an object literal's or a constructor's receiver, not an array (its own
// test: poolTake and objectCandidate) -- or the value kept from one
// (OpKept): it makes the object's shape and its prototype's cells known,
// its reads of its holders a holder's cell (OpHolderCell), peeled or not.
// An array's kind and elements, an object a call of Go makes, and the
// values the object's properties hold are not: their guards leave with
// the copy.
func madeBefore(o *Value) bool {
	if o.Op == OpKept && len(o.Args) == 2 {
		o = o.Args[1]
	}
	site := poolTake(o)
	return site != nil && objectCandidate(o, site)
}

// takeChecked is, of v, a new Array(...) escape analysis may leave unmade
// (poolTake, arrayCandidateLen), the constructor its take checks when it
// is left unmade -- an objectof of it and its identity (escaper's take),
// guards that read no memory -- or nil. Before escape analysis it is a
// call, which reads and writes what any call does; after it, a guard of
// one operand the copy's check takes out of the loop, as the repeated
// takes out an objectof. Not a construction's receiver: its take checks
// its constructor's prototype too (OpProtoIs), a guard that reads memory,
// which stays in the loop peeled or not -- extra_carried_short's loop was
// peeled for it, its code in the loop the same.
func (b *builder) takeChecked(v *Value) *Value {
	if v.Op != OpCall || v.State == nil || len(v.Args) == 0 {
		return nil
	}
	site := poolTake(v)
	if site == nil || !site.Array || !site.Alloc || site.Literal {
		return nil
	}
	if _, ok := arrayCandidateLen(b.f, v, site); ok {
		return v.Args[0]
	}
	return nil
}

// resumeOfTake reports whether p is the root's resume entry (Entry's
// Resume) after a call in blocks, the loop's own, that takes an object or
// an array from its pool escape analysis may leave unmade (poolTake, with
// objectCandidate or arrayCandidateLen, its candidates): escape analysis
// drops such an entry where the object is left unmade (escaper's
// syncEntries), and the loop's blocks are then the copy's to dominate.
// The call is the last of the register instruction before the entry's
// PC, by the slot IR's Origin. Where the object escapes after all, the
// entry stays and the copy takes nothing out: TestJITPeelsWhereAGuardLeaves
// names such a loop.
func (b *builder) resumeOfTake(p *Block, blocks []*Block) bool {
	if len(p.Preds) != 0 || p.PC >= 0 {
		return false
	}
	pc := -1
	for _, en := range b.f.Entries {
		if en.Block == p {
			if en.Resume {
				pc = en.PC
			}
			break
		}
	}
	prog := b.root.p
	if pc <= 0 || pc > len(prog.Origin) {
		return false
	}
	origin := prog.Origin[pc-1]
	for _, blk := range blocks {
		for _, v := range blk.Values {
			if v.Op != OpCall || v.State == nil || v.State.Inline != nil {
				continue
			}
			if s := v.State.Site; s < 0 || s >= pc || prog.Origin[s] != origin {
				continue
			}
			site := poolTake(v)
			if site == nil {
				return false
			}
			_, array := arrayCandidateLen(b.f, v, site)
			return array || objectCandidate(v, site)
		}
	}
	return false
}

// holderStays reports whether c, a property's cell of an object made before
// the loop (madeBefore), is a prototype's that stays in the loop, with the
// load of it and the load's guards, peeled or not: of an object escape
// analysis leaves unmade, the cell is a holder's (OpHolderCell), which load
// elimination gives no place, so that the copy's load is not found again:
// the micro-benchmark method_call_leaf's loop, which calls a method of its
// object's prototype, stays unpeeled.
// Escape analysis leaves the object unmade where nothing needs it made
// before the loop or in it (needsMade), in the blocks filled; where the
// walk back from the loop does not come to what made it -- it was made
// before a loop around this one, what follows this one there not filled --
// that is not known, and it does not stay.
func (q *peelInvariant) holderStays(c *Value) bool {
	if !readsHolders(c) {
		return false
	}
	o := guarded(c.Args[0])
	x, xb, xa, made := q.outside, q.before, q.beforeAt, q.made
	ok := q.invariant(o, 0)
	obj := q.outside
	q.outside, q.before, q.beforeAt, q.made = x, xb, xa, made
	if !ok || obj == nil || !madeBefore(obj) {
		return false
	}
	for _, blk := range q.blocks {
		for _, v := range blk.Values {
			if q.needsMade(v, obj) {
				return false
			}
		}
	}
	found := false
	q.eachBefore(func(v *Value, _ bool) bool {
		if v == obj {
			found = true
			return true
		}
		return q.needsMade(v, obj)
	})
	return found
}

// needsMade reports whether v uses obj, an object made before the loop or
// the value kept from one, as escape analysis does not leave it unmade for
// (escaper's use): as anything but the object of a guard that it is one or
// of a property's operation.
func (q *peelInvariant) needsMade(v, obj *Value) bool {
	for i, a := range v.Args {
		if a = guarded(a); a != obj && !(a.Op == OpPhi && a.Block == q.h && q.sameBefore(a, obj, 0)) {
			continue
		}
		switch v.Op {
		case OpObjectOf, OpCheckInit:
			continue
		case OpPropRead, OpPropCell:
			if i == 0 && !v.Upvalue && !v.Global {
				continue
			}
		case OpPropWrite:
			if i == 0 && v.Type == None && !v.Upvalue && !v.Global {
				continue
			}
		}
		return true
	}
	return false
}

// eachBefore calls visit with the values of the blocks on the ways to the
// loop, from the one before its copy back, each block's last first, until
// visit says to stop: every says the block is on every way there. Past a
// join it visits the blocks between it and the block every way to it comes
// through (dominatorOf), then that block. It ends at the function's start
// and at a loop: at one around this loop, whose other blocks may not be
// filled, and at one before it, so that of loops one after another each
// looks at the code since the last, not at all of it again.
func (q *peelInvariant) eachBefore(visit func(v *Value, every bool) bool) {
	if len(q.first.Preds) != 1 {
		return
	}
	b := q.b
	values := func(x *Block, every bool) bool {
		for i := len(x.Values) - 1; i >= 0; i-- {
			if visit(x.Values[i], every) {
				return true
			}
		}
		return false
	}
	for x := q.first.Preds[0]; x != nil; {
		if values(x, true) || slices.Contains(x.Backedge, true) {
			return
		}
		if len(x.Preds) == 1 {
			x = x.Preds[0]
			continue
		}
		d := b.dominatorOf(x)
		if d == nil {
			return
		}
		b.peelStamp++
		work := append(b.peelWork[:0], x.Preds...)
		for len(work) > 0 {
			y := work[len(work)-1]
			work = work[:len(work)-1]
			b.peelSeen = growInt32At(b.peelSeen, y.ID)
			if y == d || b.peelSeen[y.ID] == b.peelStamp {
				continue
			}
			b.peelSeen[y.ID] = b.peelStamp
			if slices.Contains(y.Backedge, true) || values(y, false) {
				b.peelWork = work[:0]
				return
			}
			work = append(work, y.Preds...)
		}
		b.peelWork = work[:0]
		x = d
	}
}

// dominatorOf is the block every way to x, a filled block, comes through
// last, or nil for none: kept by block (peelDom), with how many dominate
// it, so that each block's is found once.
func (b *builder) dominatorOf(x *Block) *Block { return b.dominator(x).at }

func (b *builder) dominator(x *Block) peelDominator {
	for len(b.peelDom) <= x.ID {
		b.peelDom = append(b.peelDom, peelDominator{})
	}
	if d := b.peelDom[x.ID]; d.depth != 0 {
		return d
	}
	var at *Block
	for i, p := range x.Preds {
		// A back edge's block is dominated by its header.
		if i < len(x.Backedge) && x.Backedge[i] {
			continue
		}
		if at == nil {
			at = p
			continue
		}
		for at != p && at != nil && p != nil {
			if b.dominator(at).depth >= b.dominator(p).depth {
				at = b.dominator(at).at
			} else {
				p = b.dominator(p).at
			}
		}
		if at == nil || p == nil {
			at = nil
			break
		}
	}
	d := peelDominator{at: at, depth: 1}
	if at != nil {
		d.depth = b.dominator(at).depth + 1
	}
	b.peelDom[x.ID] = d
	return d
}

// peelDominator is a block's immediate dominator and one past how many
// dominate it, 0 where it is not found yet (dominatorOf).
type peelDominator struct {
	at    *Block
	depth int32
}

// loadsAgain reports whether v is a load of a cell that load elimination
// gives a place (facts.go's walk): a global binding's, read while the
// global object's bindings have changed but by appends (Value's Epoch); a
// lexical binding's; a constant global's; a property's, of a shape, its
// prototypes', a few shapes' or a megamorphic cache's; a captured
// binding's; an element's.
// Of the same cell, in a loop that writes nothing of what it reads
// (loopWrites), it is the load before the loop again.
func loadsAgain(v *Value) bool {
	if v.Op != OpLoadCell {
		return false
	}
	switch c := v.Args[0]; c.Op {
	case OpGlobalCell:
		return c.Epoch != 0 && c.Holders() != nil
	case OpPropCell:
		return checksShape(c) || readsHolders(c) || readsCases(c) || readsMega(c)
	case OpUpvalueCell:
		return c.Index >= 0 && c.Index < 1<<30 && c.Aux >= 0 && c.Aux <= 2
	case OpLexCell, OpElemCell:
		return true
	case OpConstCell:
		return constantGlobal(c)
	}
	return false
}

// loopKills is what values -- a loop's, or one -- kill of what loads and
// property operations find, by load elimination's classes (facts.go's
// cellKills, the walk's own account of them): fixed, a bit for each fixed
// class; keyed, the interned classes' keys, the shapes' and the cells';
// elements, whether one writes an element or a typed code's heap, or
// pushes, pops or sorts an array's.
type loopKills struct {
	fixed    uint32
	keyed    [][2]uint64
	elements bool
}

// add adds what v kills.
func (w *loopKills) add(v *Value) {
	cellKills(v, func(c int32) { w.fixed |= 1 << c }, func(key [2]uint64) {
		if !slices.Contains(w.keyed, key) {
			w.keyed = append(w.keyed, key)
		}
	})
	switch v.Op {
	case OpElemWrite, OpElemStore, OpBigElemWrite, OpHeapStore:
		w.elements = true
	case OpCall:
		w.elements = w.elements || !allocates(v) && (pushOrPop(v) || writesElements(v))
	}
}

// any reports whether w kills anything.
func (w *loopKills) any() bool { return w.fixed != 0 || len(w.keyed) != 0 || w.elements }

// reads reports whether w kills what the walk knows of the cell the
// property or binding operation c finds, or of its object's or holders'
// shapes (cellReads); of an element's cell, or one the walk gives no
// place, whether it kills anything.
func (w *loopKills) reads(c *Value) bool {
	hit := false
	if !cellReads(c, func(f int32) { hit = hit || w.fixed&(1<<f) != 0 }, func(key [2]uint64) {
		hit = hit || slices.Contains(w.keyed, key)
	}) {
		return w.any()
	}
	return hit
}

// kill reports whether w may write the cell the load v (loadsAgain)
// reads.
func (w *loopKills) kill(v *Value) bool { return w.reads(v.Args[0]) }

// loopWrites is what the values of blocks kill (loopKills), into w.
func loopWrites(w *loopKills, blocks []*Block) {
	w.fixed, w.keyed, w.elements = 0, w.keyed[:0], false
	for _, blk := range blocks {
		for _, v := range blk.Values {
			w.add(v)
		}
	}
}

// peekVar is slot's value at the end of blk, of the loop with header h
// whose blocks are filled but for the copy's, as readVar would find it,
// without making a phi: nil where its predecessors differ, or where it is
// defined in none of the blocks back to the header.
func (b *builder) peekVar(slot int, blk, h *Block, memo map[*Block]*Value) *Value {
	if v := b.defs.get(blk.ID, slot); v != nil {
		return v
	}
	if ls := &b.last[blk.ID]; ls.s != nil && slot >= ls.fr.base && slot < ls.fr.base+ls.n {
		if v := ls.s.Slot(slot); v != nil {
			return v
		}
	}
	if blk == h {
		return nil
	}
	if v, ok := memo[blk]; ok {
		return v
	}
	memo[blk] = nil
	var v *Value
	for i, p := range blk.Preds {
		pv := b.peekVar(slot, p, h, memo)
		if pv == nil || i > 0 && pv != v {
			v = nil
			break
		}
		v = pv
	}
	memo[blk] = v
	return v
}

// beforeLoops is x, a value from outside the loop with header h, as the
// loops around that loop leave it, once Optimize takes each phi of one
// value but itself for that value: where x is a phi a header of one of
// them made while it was unsealed -- its back edges not yet filled, as
// the loop inside it is filled first -- of a slot no instruction of that
// loop may write (unwrittenIn), each of its back edges brings the phi
// itself once filled, and the phi is the slot's value on the one way into
// that loop; where x is a phi of a block filled whose arguments, each so
// seen through, are one value but x, it is that value. The value found is
// asked again, to a few phis deep, and what a constant folds, or an object
// made before the loop is, peeled or not. Any other x is itself. at is the
// block before the outermost header it saw past along one way, where the
// value is found, nil for none or past a merge. memo is peekVar's.
func (b *builder) beforeLoops(x *Value, h *Block, memo map[*Block]*Value) (*Value, *Block) {
	budget := 64
	return b.seeBefore(x, h, memo, 4, &budget)
}

// seeBefore is beforeLoops' look at x, depth phis deep, budget phis in
// all.
func (b *builder) seeBefore(x *Value, h *Block, memo map[*Block]*Value, depth int, budget *int) (*Value, *Block) {
	var at *Block
	for x.Op == OpPhi && x.Block != h && depth > 0 {
		if *budget--; *budget < 0 {
			return x, at
		}
		blk := x.Block
		if blk.ID < len(b.sealed) && !b.sealed[blk.ID] {
			slot := -1
			for _, sp := range b.incomplete[blk.ID] {
				if sp.phi == x {
					slot = sp.slot
					break
				}
			}
			var in *Block
			for i, p := range blk.Preds {
				if i < len(blk.Backedge) && blk.Backedge[i] {
					continue
				}
				if in != nil {
					return x, at
				}
				in = p
			}
			if slot < 0 || in == nil || !b.unwrittenIn(blk, slot) {
				return x, at
			}
			clear(memo)
			y := b.peekVar(slot, in, nil, memo)
			if y == nil {
				return x, at
			}
			x, at = y, in
			continue
		}
		if len(x.Args) == 0 || len(x.Args) != len(blk.Preds) {
			return x, at
		}
		var one *Value
		for _, a := range x.Args {
			if a == x {
				continue
			}
			if a.Op == OpPhi {
				a, _ = b.seeBefore(a, h, memo, depth-1, budget)
			}
			if a == x || a == one {
				continue
			}
			if one != nil {
				return x, at
			}
			one = a
		}
		if one == nil {
			return x, at
		}
		x, at, depth = one, nil, depth-1
	}
	return x, at
}

// peelOuter is what unwrittenIn found of a loop: its header, and the
// registers of its frame an instruction of the loop may write, by
// register, or nil where the loop is entered past its header.
type peelOuter struct {
	header  *Block
	written []bool
}

// unwrittenIn reports whether slot, a register of the frame of the loop
// with header oh, is one no instruction of that loop may write: of the
// frame's code from oh's PC to its last back edge there, as register code
// lays a loop, each instruction's result and second result (ir.Program's
// Writes), its Dest whatever its op, and a call's window -- the callee's
// frame, past the function and its receiver, whose registers it may write
// -- its operand converted in place (Left) and the receiver's register,
// which a derived constructor's super(...) binds; an exception handler's
// register, given what was thrown, of a handler in the loop. That is all
// that writes a register: a callee inlined in the loop has slots of its
// own past its caller's, a captured binding is assigned in its cell, which
// a call may write and the builder reads anew (reloadUpvalues), and the
// slot is not taken for one (ir.Program's IsCaptured), nor for a callback's
// captured binding, which an inlined callee assigns in its caller's slot
// (InlineSite's Captured); code that runs with or eval is not compiled.
// Not where the loop is entered past its header: an entry's loads, where
// Go goes on in the loop, or an edge from outside the loop, bring the
// slot's value from elsewhere.
func (b *builder) unwrittenIn(oh *Block, slot int) bool {
	var w []bool
	found := false
	for _, o := range b.peelOuter {
		if o.header == oh {
			w, found = o.written, true
			break
		}
	}
	fr := b.frameAt(oh)
	if !found {
		w = b.outerWrites(fr, oh)
		b.peelOuter = append(b.peelOuter, peelOuter{header: oh, written: w})
	}
	r := slot - fr.base
	return w != nil && r >= 0 && r < len(w) && !w[r] && !fr.p.IsCaptured(r) && !b.capturedIn(fr, oh, slot)
}

// outerWrites is unwrittenIn's registers fr's loop with header oh may
// write, by register, or nil where the loop is entered past its header or
// oh is not such a loop's.
func (b *builder) outerWrites(fr *frame, oh *Block) []bool {
	p, blockAt := fr.p, fr.blockAt
	if fr == b.root {
		blockAt = b.blockAt
	}
	h := oh.PC
	if h < 0 || h >= len(p.Code) || h >= len(blockAt) || blockAt[h] != oh || b.roleOf(oh) != 0 || p.Regs <= 0 {
		return nil
	}
	e := -1
	for pc := h; pc < len(p.Code); pc++ {
		if in := &p.Code[pc]; (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target == h && reachable(p, pc) {
			e = pc
		}
	}
	if e < 0 {
		return nil
	}
	// An entry in the loop past its header: Go goes on there with the
	// slots it loads. One at the header, code compiled for the loop's
	// frame (Func's FrameAt), is the one way into it.
	if fr == b.root {
		for _, en := range b.f.Entries {
			if en.PC > h && en.PC <= e && en.Block != nil {
				return nil
			}
		}
	}
	w := b.f.bools(p.Regs)
	mark := func(r int) {
		if r >= 0 && r < len(w) {
			w[r] = true
		}
	}
	for pc := h; pc <= e; pc++ {
		// An edge into the loop from its frame's code outside it, or from
		// an entry.
		if pc > h && pc < len(blockAt) {
			if o := blockAt[pc]; o != nil {
				for _, pr := range o.Preds {
					if pr.PC < 0 || b.frameAt(pr) == fr && (pr.PC < h || pr.PC > e) {
						return nil
					}
				}
			}
		}
		in := &p.Code[pc]
		x, y := in.Writes()
		if in.Op == ir.Insert2 || in.Op == ir.Insert3 {
			for r := x; r <= y; r++ {
				mark(r)
			}
		}
		mark(x)
		mark(y)
		mark(in.Dest)
		if in.Op == ir.Host || in.Op == ir.Call {
			mark(1)
			mark(in.Left.Slot)
			if in.Window {
				for r := in.Left.Slot; r < in.Left.Slot+2+in.Extra; r++ {
					mark(r)
				}
			}
		}
		if in.Op == ir.ParamsDead || in.Op == ir.ParamInit || in.Op == ir.ParamDefault {
			// A function's start, which no loop holds: every register.
			for r := range w {
				w[r] = true
			}
		}
	}
	for _, hd := range p.Handlers {
		if int(hd.PC) >= h && int(hd.PC) <= e {
			mark(int(hd.Reg))
		}
	}
	return w
}

// capturedIn reports whether a callee inlined in fr's loop with header oh
// assigns slot as a callback's captured binding (InlineSite's Captured).
func (b *builder) capturedIn(fr *frame, oh *Block, slot int) bool {
	inlined := fr.inlined
	if fr == b.root {
		inlined = b.inlined
	}
	for pc, c := range inlined {
		if pc >= oh.PC && capturesSlot(c, slot) {
			return true
		}
	}
	return false
}

// capturesSlot reports whether fr, a callee inlined -- with, at a call of
// several functions inlined at once, each of the others (frame's poly) --
// or a callee inlined in it assigns slot as a callback's captured binding.
func capturesSlot(fr *frame, slot int) bool {
	for _, x := range fr.frames() {
		if slices.Contains(x.site.Captured, slot) {
			return true
		}
		for _, child := range x.inlined {
			if capturesSlot(child, slot) {
				return true
			}
		}
	}
	return false
}

// unpeel drops pl's copy, of no block filled: the edges into it from
// outside the loop go to the loop's header again, which its copy's back
// edges no longer reach, and every block only the copy reached is
// dropped, the loop then as a build that never planned its copy would
// have it.
func (b *builder) unpeel(pl *peeledLoop) {
	h, first := pl.header, pl.first
	preds := b.f.blockList(len(first.Preds) + len(h.Preds))[:0]
	back := b.f.bools(len(first.Preds) + len(h.Preds))[:0]
	for _, p := range first.Preds {
		for i, s := range p.Succs {
			if s == first {
				p.Succs[i] = h
			}
		}
		preds = append(preds, p)
		back = append(back, false)
	}
	for i, p := range h.Preds {
		if b.roleOf(p) != rolePoll {
			preds = append(preds, p)
			back = append(back, h.Backedge[i])
		}
	}
	h.Preds, h.Backedge = preds, back
	first.Preds = nil
	b.drop(first)
	work := append(b.peelOrder[:0], first)
	for len(work) > 0 {
		x := work[len(work)-1]
		work = work[:len(work)-1]
		for _, s := range x.Succs {
			if s == h || b.peelDropped(s) {
				continue
			}
			keep, kb := s.Preds[:0], s.Backedge[:0]
			for i, p := range s.Preds {
				if p != x {
					keep = append(keep, p)
					kb = append(kb, s.Backedge[i])
				}
			}
			s.Preds, s.Backedge = keep, kb
			if len(s.Preds) == 0 {
				b.drop(s)
				work = append(work, s)
			}
		}
	}
	b.peelOrder = work[:0]
	// The callees planned again for the copy (cloneFrame) go with it: what
	// looks at the frames inlined (closureFrames) finds the loop's alone,
	// as with a copy never planned.
	if cp := pl.fr.copyInlined; cp != nil {
		for pc := range cp {
			if pc >= pl.pc && pc <= pl.end {
				delete(cp, pc)
			}
		}
	}
	if pl.fr == b.root {
		delete(b.peeled, pl.pc)
	}
	c := &b.f.Peel
	c.Loops--
	c.Bytes -= pl.bytes
	c.Unguarded++
	b.trySeal(h)
}

// constantValue reports whether v is a constant, whose guards Optimize folds.
func constantValue(v *Value) bool {
	switch v.Op {
	case OpConst, OpConstF64, OpConstI32, OpConstSource:
		return true
	}
	return false
}

// foldsAlone reports whether Optimize folds the guard g of a by what a is,
// peeled or not: an unboxing or a check of a number or a boolean it boxed
// (simplify's OpUnboxF64, OpTruth and OpCheckInit), as a loop's read of
// a slot an `a = +a` before it wrote; or an unboxing of a phi of nothing
// but numbers (numberPhi), which unboxPhis makes a box of a Float64 phi,
// as a value two ways before a loop give it; or a check that a constant
// global is an object, or the object it is (constantObject).
func foldsAlone(g, a *Value) bool {
	return foldsSeen(g, a, nil)
}

// foldsSeen is foldsAlone, with each phi's argument a phi seen as see
// says it is, or as it is where see is nil.
func foldsSeen(g, a *Value, see func(*Value) *Value) bool {
	switch g.Op {
	case OpUnboxF64:
		budget := 64
		return a.Op == OpBoxF64 || numberPhi(a, a, 4, &budget, ir.ExitKind(g.Aux) == ir.GuardExit, see)
	case OpTruth, OpCheckInit:
		return a.Op == OpBoxF64 || a.Op == OpBoxBool
	case OpObjectOf:
		return constantObject(a) != 0
	case OpSameObject:
		return g.Index == 0 && constantObject(a) == uintptr(g.Const.Bits) && g.Const.Bits != 0
	}
	return false
}

// constantObject is the address of the object that a, a load of a constant
// global or a guard of one (guarded), is known to be, or 0.
func constantObject(a *Value) uintptr {
	if a = guarded(a); a.Op == OpLoadCell && constantGlobal(a.Args[0]) {
		return a.Args[0].IC.Object
	}
	return 0
}

// numberPhi reports whether a is a tagged phi whose arguments, all there,
// are boxed numbers, numeric constants, the phi root it is asked for, or,
// to depth, phis of such: a number on every path, which unboxPhis unboxes
// whatever unboxes it -- or, where loaded, an unboxing that speculates,
// slots loaded at an entry too, which unboxPhis unboxes there, the entry
// guarding them. It looks at budget arguments at most, each phi as see
// says it is, where see is not nil.
func numberPhi(a, root *Value, depth int, budget *int, loaded bool, see func(*Value) *Value) bool {
	if a.Op != OpPhi || a.Type != Tagged || len(a.Args) == 0 || len(a.Args) != len(a.Block.Preds) || depth == 0 {
		return false
	}
	for _, x := range a.Args {
		if *budget--; *budget < 0 {
			return false
		}
		if see != nil && x.Op == OpPhi && x != a && x != root {
			x = see(x)
		}
		switch {
		case x.Op == OpBoxF64, x.Op == OpConst && x.Const.Kind == ir.Number, x == a, x == root:
		case loaded && x.Op == OpLoadSlot && x.Block.PC < 0 && !x.Block.Generic:
		case !numberPhi(x, root, depth-1, budget, loaded, see):
			return false
		}
	}
	return true
}

// loadGuardedBefore reports whether a guard g of a, a load (loadsAgain)
// or a guard of one operand (an objectof, of a property's load or of a
// value from outside the loop, whose own guard before the loop is another
// value until Optimize merges the two), repeats a guard made before the
// loop, in a block on every way to it (eachBefore), of the same value
// found again (sameBefore), with nothing between that kills a load of it:
// load elimination finds the loop's loads to be those, which the loop
// kills nothing of either, and Optimize's repeated takes the guard out of
// the loop, peeled or not. Mandreel's functions read their heap's typed
// arrays from globals before their loops too, and had their loops peeled
// for nothing.
func (q *peelInvariant) loadGuardedBefore(g, a *Value) bool {
	var loadsBuf [8]*Value
	loads := loadsOf(a, loadsBuf[:0], 8)
	if len(loads) == 0 && (len(a.Args) != 1 || a.State == nil || !a.Op.isGuard() || a.Op.readsMemory()) {
		return false
	}
	var keys [4][2]uint64
	var one loopKills
	found := false
	q.eachBefore(func(v *Value, every bool) bool {
		// Back from the loop: a write of the cell after the guard found
		// before it is one load elimination does not see past.
		if every && v.Op == g.Op && len(v.Args) != 0 && v.Const == g.Const && v.Index == g.Index && v.Type == g.Type && q.sameBefore(a, v.Args[0], 8) {
			found = true
			return true
		}
		one.fixed, one.keyed, one.elements = 0, keys[:0], false
		one.add(v)
		for _, l := range loads {
			if one.kill(l) {
				return true
			}
		}
		return false
	})
	return found
}

// shapeCheckedBefore reports whether the property operation g's check of
// its object (shapeGuard) is made before the loop, in a block on every
// way to it (eachBefore): an operation of the same object found again
// (sameBefore), or of outside, the object's value before the loop where
// the loop's is a phi of its header, of g's shape and holders, with
// nothing between, on any way, that kills its shapes or a load of its
// object (cellKills). The walk finds the object of that shape at the
// loop's header, and the loop's operation checks nothing, peeled or not:
// at most it finds the cell again, of a property read in the loop alone.
func (q *peelInvariant) shapeCheckedBefore(g, outside *Value) bool {
	if readsCases(g) {
		return false
	}
	obj := g.Args[0]
	var loadsBuf [8]*Value
	loads := loadsOf(obj, loadsBuf[:0], 8)
	var keys [4][2]uint64
	var one loopKills
	found := false
	q.eachBefore(func(v *Value, every bool) bool {
		sameObj := every && len(v.Args) != 0 && (q.sameBefore(obj, v.Args[0], 8) || outside != nil && guarded(v.Args[0]) == outside)
		if sameObj && (v.Op == OpPropCell || v.Op == OpPropRead || v.Op == OpPropWrite) && v.Const.Bits == g.Const.Bits &&
			(checksShape(v) && checksShape(g) || readsHolders(v) && readsHolders(g) && v.Holders() != nil && g.Holders() != nil &&
				v.Holders().Holders == g.Holders().Holders && slices.Equal(v.Holders().More, g.Holders().More)) {
			found = true
			return true
		}
		// A write that adds a property along one transition, as a
		// constructor's do, leaves its object of the shape it adds to
		// (facts.go's added); the read of a prototype's property of an
		// object so known is of the holder's cell (OpHolderCell),
		// peeled or not.
		if sameObj && v.Op == OpPropWrite && !v.Upvalue && !v.Global && len(v.Adds()) == 0 && v.Add() != nil &&
			uint64(v.Add().Next) == g.Const.Bits {
			found = true
			return true
		}
		one.fixed, one.keyed, one.elements = 0, keys[:0], false
		if one.add(v); one.reads(g) {
			return true
		}
		for _, l := range loads {
			if one.kill(l) {
				return true
			}
		}
		return false
	})
	return found
}

// guarded is x past the guards of one operand (objectof) of it.
func guarded(x *Value) *Value {
	for len(x.Args) == 1 && x.State != nil && x.Op.isGuard() && !x.Op.readsMemory() {
		x = x.Args[0]
	}
	return x
}

// sameBefore reports whether x, a value of the loop, is y, one before it,
// found again, to depth: the same value, a phi of the loop's header whose
// slot the loop leaves as it found it, of y before the loop (invariant's
// outside), or a load of the same cell -- a
// cell operation of the same op, site's shape, index, key and epoch, of
// the same operands -- or a guard of one operand (an objectof) of the
// same, which load elimination and Optimize's repeated find to be y where
// nothing between kills the loads (loadsOf).
func (q *peelInvariant) sameBefore(x, y *Value, depth int) bool {
	if x == y {
		return true
	}
	if x.Op == OpPhi && x.Block == q.h {
		o, ob, oa, made := q.outside, q.before, q.beforeAt, q.made
		same := q.invariant(x, 0) && q.outside == y
		q.outside, q.before, q.beforeAt, q.made = o, ob, oa, made
		return same
	}
	if depth == 0 || x.Op != y.Op || len(x.Args) != len(y.Args) || x.Const != y.Const || x.Index != y.Index || x.Key != y.Key ||
		x.Epoch != y.Epoch || x.Type != y.Type {
		return false
	}
	switch x.Op {
	case OpLoadCell, OpPropCell, OpGlobalCell, OpLexCell, OpUpvalueCell, OpConstCell:
	default:
		if len(x.Args) != 1 || x.State == nil || !x.Op.isGuard() || x.Op.readsMemory() {
			return false
		}
	}
	for i := range x.Args {
		if !q.sameBefore(x.Args[i], y.Args[i], depth-1) {
			return false
		}
	}
	return true
}

// loadsOf appends to loads the loads (loadsAgain) a value sameBefore
// follows is of, to depth: a's own, through guards of one operand and the
// operands of the loads' cells.
func loadsOf(a *Value, loads []*Value, depth int) []*Value {
	for ; depth > 0; depth-- {
		switch {
		case loadsAgain(a):
			loads = append(loads, a)
			c := a.Args[0]
			if len(c.Args) != 1 {
				return loads
			}
			a = c.Args[0]
		case len(a.Args) == 1 && a.State != nil && a.Op.isGuard() && !a.Op.readsMemory():
			a = a.Args[0]
		default:
			return loads
		}
	}
	return loads
}

// guardedBefore reports whether a guard g repeats -- of its op, of a, its
// operand's value before the loop, or of before, a's value before the
// loops around the loop (beforeLoops), and what it asks (Optimize's
// repeated) -- is made before the loop, in a block
// every way to its copy comes through (guardedFrom): where the loop's test
// before its first turn, which the lowering copies there, checks what the
// loop's does, or anywhere above it; and, where a is a phi beforeLoops saw
// through, past the headers of the loops around it, which each such
// header's back edges cannot bring before's guard around. Optimize would
// replace the loop's guard with that one, peeled or not, once it finds
// the phis to be before.
func (q *peelInvariant) guardedBefore(g, a, before *Value, at *Block) bool {
	if len(q.first.Preds) == 1 && q.guardedFrom(g, a, before, q.first.Preds[0]) {
		return true
	}
	return at != nil && q.guardedFrom(g, before, before, at)
}

// guardedFrom is guardedBefore's walk back from x: whether a guard g
// repeats of a or of before is in x or in a block every way to x comes
// through, back to the block before's is: past a join, the block every way
// to it comes through last (dominatorOf), what is made on one way to it
// being no guard on the others. A guard reads no memory, so that nothing
// between takes it back. It ends at a loop before this one, as eachBefore
// does: of loops one after another each looks at the code since the last,
// where a walk to the function's start would look at all of it again at
// each, a compile's time growing with their square. A loop around this one
// is no such loop: its header, whose back edges are not filled yet, is
// gone past for before, where a is what its phi is seen to be.
func (q *peelInvariant) guardedFrom(g, a, before *Value, x *Block) bool {
	for {
		if q.guardsOf(g, a, before, x) {
			return true
		}
		if x == before.Block {
			return false
		}
		if len(x.Preds) == 1 {
			x = x.Preds[0]
			continue
		}
		for i, p := range x.Preds {
			if i < len(x.Backedge) && x.Backedge[i] && (before == a || q.b.filled[p.ID]) {
				return false
			}
		}
		if x = q.b.dominatorOf(x); x == nil {
			return false
		}
	}
}

// guardsOf reports whether a guard g repeats is in x: of a, of before, or
// of a phi that is before as the loops around the loop leave it
// (beforeLoops), as the variable is in such a loop's body, between the two.
func (q *peelInvariant) guardsOf(g, a, before *Value, x *Block) bool {
	for _, v := range x.Values {
		if v.Op != g.Op || len(v.Args) == 0 || g.Op != OpCheckInit && (v.Const != g.Const || v.Index != g.Index || v.Type != g.Type) {
			continue
		}
		y := v.Args[0]
		if y != a && y != before && y.Op == OpPhi {
			y, _ = q.b.beforeLoops(y, q.h, q.memo)
		}
		if y == a || y == before {
			return true
		}
	}
	return false
}
