package ssa

import "slices"

// Facts across the control flow graph.
//
// What a property operation checked stays true until something changes
// it: an object of the shape one checked is of that shape until a
// transition from that shape or a call that may run code. knownFacts
// follows those facts in one forward walk of the dominator tree, an undo
// log putting back what a block changed when the walk leaves it, and marks
// each property operation whose object is known to be of the shape it
// names (Value's ShapeKnown): it checks nothing.
//
// A block of one predecessor, its dominator, starts with what that one
// ends knowing. A merge starts with what its dominator ended knowing less
// what any path from there to it may kill, and with what every one of its
// predecessors established and holds at its end: the facts meet by
// intersection. A predecessor whose dominator is the merge's -- the arm of
// an if of one block -- is met exactly: what it established, and what the
// dominator knew that the arm does not kill. One of a deeper arm is met by
// what its own block established alone. A loop's header starts with what
// its predecessors from outside the loop give it, less what the loop's
// body may kill (loops.go's effects summary): a fact of an object the
// loop does not touch survives the header, and so the loop. The walk is
// linear in the function: each merge walks its predecessors' dominator
// chains up to its own dominator once, each block of them once, and reads
// each predecessor's own facts once; a block's chain is walked again by
// each merge it is under, as many as the merges around it nest.
//
// What kills what, by class -- the objects of a shape, every object's
// shape, everything -- each with a version that a kill makes new: a fact
// holds while the versions it was found at are its classes' still.
//   - A transition, a write that adds a property along a shape the site
//     met, kills the objects known to be of the shape it adds from, the
//     only ones that may be its object: a transition forgets only its own
//     object. Its object is then of the shape it adds to, where it adds
//     along one transition alone.
//   - A megamorphic write, which may add a property its cache's entry
//     names to an object of any shape, kills every object's shape.
//   - A call kills everything but a call of Go that runs nothing and
//     changes no shape (shapeSafeGo). A loop's poll runs no script.

// Kill classes: the one a call makes new, the one a megamorphic write
// does; the shapes' classes follow, interned.
const (
	memoryClass = 0
	shapesClass = 1
	firstClass  = 2
)

// fact is one thing the walk knows of an object: that it is of shape (0
// for nothing known), found at versions ver of its shape's class cls, mem
// of memoryClass and wide of shapesClass.
type fact struct {
	shape          uint64
	cls            int32
	ver, mem, wide int32
}

// factUndo is an entry of the walk's tables it changed, and what it was:
// an object's fact (by value ID), or, version, a class's version.
type factUndo struct {
	at      int32
	version bool
	old     fact
	_       [0]func() // never compared: no equality function
}

// factEntry is a fact a predecessor of a merge established and ends with:
// the object's value ID, and its shape there, or 0 for none.
type factEntry struct {
	obj   int32
	shape uint64
	_     [0]func() // never compared: no equality function
}

// factGroup is what one predecessor of a merge gives it: its own block's
// facts, entries[start:end], and the next group of the merge, one past its
// index, or 0.
type factGroup struct {
	pred, start, end, next int32
}

// factCand is a fact a merge may start with, from its predecessors'
// groups: base if its dominator ended knowing it, cls its shape's class.
type factCand struct {
	obj         int32
	shape       uint64
	cls         int32
	base, alive bool
	_           [0]func() // never compared: no equality function
}

// factWalk is a block on the walk's path: the block, the undo log's length
// when the walk entered it, and the next of its children to walk (-2 until
// the block is entered).
type factWalk struct {
	b, mark, child int32
}

// factScratch is knownFacts' tables, kept in the scratch.
type factScratch struct {
	loops    loopForest
	classes  map[uint64]int32
	versions []int32
	next     int32
	// shapes is, by value ID, what is known of the object.
	shapes []fact
	undo   []factUndo
	// own and region are each block's kills, by block ID the ranges
	// ownAt and regionAt (two entries each) of them: its own, and those of
	// the paths to it from its dominator (a loop's header's, its body's
	// too).
	own, region     []int32
	ownAt, regionAt []int32
	// stamp is, by class, the epoch that listed it last; visit, by block
	// ID, the merge whose chains walked it last; meets, by block ID, its
	// forward predecessors that run.
	stamp, visit, meets []int32
	// entered is, by block ID, 1 once the walk has entered the block.
	entered []int32
	epoch   int32
	// groupHead is, by block ID, one past the index of a merge's first
	// group (factGroup); seen and seenAt, by value ID, a stamp and an
	// index or a shape of the walk's dedup.
	groupHead []int32
	groups    []factGroup
	entries   []factEntry
	seen      []int32
	seenAt    []uint64
	cands     []factCand
	walk      []factWalk
}

// class is the class of the objects of shape, interned.
func (k *factScratch) class(shape uint64) int32 {
	c, ok := k.classes[shape]
	if !ok {
		c = int32(firstClass + len(k.classes))
		k.classes[shape] = c
		k.versions = append(k.versions, 0)
		k.stamp = append(k.stamp, 0)
	}
	return c
}

// set makes x what is known of object obj, logged for the walk to undo.
func (k *factScratch) set(obj int, x fact) {
	k.undo = append(k.undo, factUndo{at: int32(obj), old: k.shapes[obj]})
	k.shapes[obj] = x
}

// bump gives class c a new version: whatever was found at the old one no
// longer holds.
func (k *factScratch) bump(c int32) {
	k.undo = append(k.undo, factUndo{at: c, version: true, old: fact{ver: k.versions[c]}})
	k.next++
	k.versions[c] = k.next
}

// undoTo puts back every entry changed since the log was mark long.
func (k *factScratch) undoTo(mark int) {
	for i := len(k.undo) - 1; i >= mark; i-- {
		u := &k.undo[i]
		if u.version {
			k.versions[u.at] = u.old.ver
		} else {
			k.shapes[u.at] = u.old
		}
	}
	k.undo = k.undo[:mark]
}

// found is the fact that an object is of shape, found now.
func (k *factScratch) found(shape uint64) fact {
	c := k.class(shape)
	return fact{shape: shape, cls: c, ver: k.versions[c], mem: k.versions[memoryClass], wide: k.versions[shapesClass]}
}

// shapeOf is the shape the object of value ID obj is known to be of, or 0.
func (k *factScratch) shapeOf(obj int) uint64 {
	x := k.shapes[obj]
	if x.shape == 0 || x.ver != k.versions[x.cls] || x.mem != k.versions[memoryClass] || x.wide != k.versions[shapesClass] {
		return 0
	}
	return x.shape
}

// kills calls kill with each class v kills (see the file's comment).
func (k *factScratch) kills(v *Value, kill func(int32)) {
	switch v.Op {
	case OpCall:
		if changesShapes(v) {
			kill(memoryClass)
		}
	case OpPropWrite:
		if v.Upvalue || v.Global {
			// A binding's cell, no object's.
			return
		}
		if v.Megamorphic() {
			kill(shapesClass)
		}
		if add := v.Add(); add != nil {
			kill(k.class(uint64(add.From)))
		}
		for _, add := range v.Adds() {
			kill(k.class(uint64(add.From)))
		}
	}
}

// added is what a write that adds a property knows after it, its kills
// made: its object is of the shape it adds to, where it adds along one
// transition and stores to no property it has; otherwise of none known.
func (k *factScratch) added(v *Value) {
	add := v.Add()
	if add == nil && len(v.Adds()) == 0 || v.Upvalue || v.Global || len(v.Args) == 0 {
		return
	}
	obj := v.Args[0].ID
	if add != nil && len(v.Adds()) == 0 && v.Const.Bits == 0 && len(v.Cases()) == 0 && !v.Megamorphic() && v.Type != Bool && add.Next != 0 {
		k.set(obj, k.found(uint64(add.Next)))
		return
	}
	k.set(obj, fact{})
}

// knownFacts marks the property operations whose object's shape is known
// (Value's ShapeKnown), dom f's dominator tree.
func knownFacts(f *Func, dom *domTree) {
	n := len(f.Blocks)
	k := &f.scr().facts
	if k.classes == nil {
		k.classes = map[uint64]int32{}
	}
	clear(k.classes)
	k.versions = append(k.versions[:0], make([]int32, firstClass)...)
	k.stamp = append(k.stamp[:0], make([]int32, firstClass)...)
	k.next, k.epoch = 0, 0
	// Each block's own kills, before the walk: a loop's header asks those
	// of its body, which the walk has not met.
	k.ownAt = growInt32(k.ownAt, 2*n)
	k.regionAt = growInt32(k.regionAt, 2*n)
	k.own, k.region = k.own[:0], k.region[:0]
	addOwn := func(c int32) {
		if k.stamp[c] != k.epoch {
			k.stamp[c] = k.epoch
			k.own = append(k.own, c)
		}
	}
	for _, b := range f.Blocks {
		k.epoch++
		k.ownAt[2*b.ID] = int32(len(k.own))
		for _, v := range b.Values {
			v.ShapeKnown = false
			k.kills(v, addOwn)
		}
		k.ownAt[2*b.ID+1] = int32(len(k.own))
	}
	k.loops.build(f, dom)
	k.loops.summarize(f, len(k.versions), func(id int) []int32 { return k.own[k.ownAt[2*id]:k.ownAt[2*id+1]] })
	// Each block's forward predecessors that run, which a merge counts.
	k.meets = growInt32(k.meets, n)
	k.visit = growInt32(k.visit, n)
	k.groupHead = growInt32(k.groupHead, n)
	k.entered = growInt32(k.entered, n)
	for _, b := range f.Blocks {
		if dom.idom[b.ID] < 0 {
			continue
		}
		k.epoch++
		for i, p := range b.Preds {
			if backEdge(dom, b, i) || dom.idom[p.ID] == -2 || k.visit[p.ID] == k.epoch {
				continue
			}
			k.visit[p.ID] = k.epoch
			k.meets[b.ID]++
		}
	}
	k.shapes = idTable(k.shapes, f.nextID)
	k.seen = growInt32(k.seen, f.nextID)
	k.seenAt = idTable(k.seenAt, f.nextID)
	k.undo, k.groups, k.entries = k.undo[:0], k.groups[:0], k.entries[:0]

	// The dominator tree's children, each block's first and the next of
	// its siblings, in the blocks' order: a merge's forward predecessors
	// are walked before it.
	first, next := f.ints(n), f.ints(n)
	for i := range first {
		first[i] = -1
	}
	for id := n - 1; id >= 0; id-- {
		if up := dom.idom[id]; up >= 0 {
			next[id], first[up] = first[up], id
		}
	}
	walk := k.walk[:0]
	for root := range n {
		if dom.idom[root] != -1 {
			continue
		}
		walk = append(walk, factWalk{b: int32(root), mark: int32(len(k.undo)), child: -2})
		for len(walk) > 0 {
			top := &walk[len(walk)-1]
			if top.child == -2 {
				b := f.Blocks[top.b]
				k.enter(f, dom, b)
				k.block(b)
				k.leave(dom, b, int(top.mark))
				top.child = int32(first[b.ID])
			}
			if c := top.child; c >= 0 {
				top.child = int32(next[c])
				walk = append(walk, factWalk{b: int32(c), mark: int32(len(k.undo)), child: -2})
				continue
			}
			k.undoTo(int(top.mark))
			walk = walk[:len(walk)-1]
		}
	}
	k.walk = walk[:0]
}

// enter makes, at block b, what the walk knows at its start, the tables
// holding what its dominator ended knowing: the kills of the paths to it
// from there are made, and a merge's predecessors' facts met.
func (k *factScratch) enter(f *Func, dom *domTree, b *Block) {
	k.entered[b.ID] = 1
	k.regionAt[2*b.ID] = int32(len(k.region))
	k.regionAt[2*b.ID+1] = int32(len(k.region))
	d := dom.idom[b.ID]
	header := hasBackedge(dom, b)
	if d < 0 || k.meets[b.ID] <= 1 && !header {
		return
	}
	k.epoch++
	ep := k.epoch
	// add lists a class among b's region's, once: ep is the epoch the
	// region's classes are stamped with.
	add := func(c int32) {
		if k.stamp[c] != ep {
			k.stamp[c] = ep
			k.region = append(k.region, c)
		}
	}
	// The union of the paths' kills: each predecessor's dominator chain
	// up to d, each block of them once.
	for i, p := range b.Preds {
		if backEdge(dom, b, i) || dom.idom[p.ID] == -2 {
			continue
		}
		for x := p.ID; x != d; x = dom.idom[x] {
			if x < 0 {
				// Not dominated by b's dominator: no path is known.
				add(memoryClass)
				break
			}
			if k.visit[x] == ep {
				break
			}
			if k.entered[x] == 0 {
				// A block the walk has not entered, its own paths' kills not
				// found yet: a cycle no back edge closes.
				add(memoryClass)
				break
			}
			k.visit[x] = ep
			for _, c := range k.own[k.ownAt[2*x]:k.ownAt[2*x+1]] {
				add(c)
			}
			for _, c := range k.region[k.regionAt[2*x]:k.regionAt[2*x+1]] {
				add(c)
			}
		}
	}
	paths := len(k.region)
	if k.meets[b.ID] > 1 {
		// meet stamps the paths' kills again, at an epoch of its own.
		k.meet(dom, b, d)
		ep = k.epoch
	}
	for _, c := range k.region[k.regionAt[2*b.ID]:paths] {
		k.bump(c)
	}
	for _, c := range k.cands {
		if c.alive {
			k.set(int(c.obj), k.found(c.shape))
		}
	}
	k.cands = k.cands[:0]
	if header {
		// The body's kills, once the facts the loop is entered with are
		// set: what the loop does not kill holds at its header.
		if l := k.loops.loopOf(b.ID); l >= 0 && int(k.loops.header[l]) == b.ID {
			for _, c := range k.loops.effects(l) {
				add(c)
			}
		} else {
			add(memoryClass)
		}
		for _, c := range k.region[paths:] {
			k.bump(c)
		}
	}
	k.regionAt[2*b.ID+1] = int32(len(k.region))
}

// meet finds, of the facts b's predecessors established, those each of
// them ends with (k.cands' alive), d b's dominator, the walk's tables what
// d ended knowing and k.stamp the kills of the paths, the current epoch's.
func (k *factScratch) meet(dom *domTree, b *Block, d int) {
	k.cands = k.cands[:0]
	// The candidates: every group's facts, each object once.
	k.epoch++
	ep := k.epoch
	groups := 0
	for g := k.groupHead[b.ID]; g != 0; g = k.groups[g-1].next {
		groups++
		gr := k.groups[g-1]
		for _, e := range k.entries[gr.start:gr.end] {
			if e.shape == 0 {
				continue
			}
			if k.seen[e.obj] != ep {
				k.seen[e.obj], k.seenAt[e.obj] = ep, uint64(len(k.cands))
				k.cands = append(k.cands, factCand{obj: e.obj, shape: e.shape, cls: k.class(e.shape), base: k.shapeOf(int(e.obj)) == e.shape, alive: true})
			} else if c := &k.cands[k.seenAt[e.obj]]; c.shape != e.shape {
				c.alive = false
			}
		}
	}
	if len(k.cands) == 0 {
		return
	}
	// Every predecessor but d gave a group; d's ends with what it knew.
	direct := false
	for i, p := range b.Preds {
		if p.ID == d && !backEdge(dom, b, i) {
			direct = true
		}
	}
	want := int(k.meets[b.ID])
	if direct {
		want--
		for i := range k.cands {
			if !k.cands[i].base {
				k.cands[i].alive = false
			}
		}
	}
	if groups != want {
		k.cands = k.cands[:0]
		return
	}
	for g := k.groupHead[b.ID]; g != 0; g = k.groups[g-1].next {
		gr := k.groups[g-1]
		k.epoch++
		gep := k.epoch
		for _, e := range k.entries[gr.start:gr.end] {
			k.seen[e.obj], k.seenAt[e.obj] = gep, e.shape
		}
		// An arm of one block, whose dominator is d: its kills are its own
		// and its paths', which its region lists.
		p := int(gr.pred)
		shallow := dom.idom[p] == d
		if shallow {
			for _, c := range k.own[k.ownAt[2*p]:k.ownAt[2*p+1]] {
				k.stamp[c] = gep
			}
			for _, c := range k.region[k.regionAt[2*p]:k.regionAt[2*p+1]] {
				k.stamp[c] = gep
			}
		}
		for i := range k.cands {
			c := &k.cands[i]
			if !c.alive {
				continue
			}
			if k.seen[c.obj] == gep {
				c.alive = k.seenAt[c.obj] == c.shape
				continue
			}
			c.alive = shallow && c.base && k.stamp[memoryClass] != gep && k.stamp[shapesClass] != gep && k.stamp[c.cls] != gep
		}
	}
	// The paths' kills, which the stamps above wrote over, again.
	ep = k.epoch + 1
	k.epoch = ep
	for _, c := range k.region[k.regionAt[2*b.ID]:] {
		k.stamp[c] = ep
	}
}

// leave records, at the end of block b, what it gives each merge it is a
// forward predecessor of, mark the undo log's length when the walk
// entered it: the facts its own block established, each object's once,
// as it ends with them. A merge's dominator gives none: it ends with what
// the merge starts from.
func (k *factScratch) leave(dom *domTree, b *Block, mark int) {
	for si, s := range b.Succs {
		if k.meets[s.ID] <= 1 || dom.idom[s.ID] == b.ID || slices.Contains(b.Succs[:si], s) {
			continue
		}
		back := false
		for i, p := range s.Preds {
			if p == b && backEdge(dom, s, i) {
				back = true
			}
		}
		if back {
			continue
		}
		k.epoch++
		ep := k.epoch
		start := int32(len(k.entries))
		for _, u := range k.undo[mark:] {
			if u.version || k.seen[u.at] == ep {
				continue
			}
			k.seen[u.at] = ep
			k.entries = append(k.entries, factEntry{obj: u.at, shape: k.shapeOf(int(u.at))})
		}
		k.groups = append(k.groups, factGroup{pred: int32(b.ID), start: start, end: int32(len(k.entries)), next: k.groupHead[s.ID]})
		k.groupHead[s.ID] = int32(len(k.groups))
	}
}

// block walks b's values: what each finds known, then what each kills and
// makes known.
func (k *factScratch) block(b *Block) {
	for _, v := range b.Values {
		if checksShape(v) {
			obj := v.Args[0].ID
			if k.shapeOf(obj) == v.Const.Bits {
				v.ShapeKnown = true
			} else {
				k.set(obj, k.found(v.Const.Bits))
			}
		}
		k.kills(v, k.bump)
		if v.Op == OpPropWrite {
			k.added(v)
		}
	}
}
