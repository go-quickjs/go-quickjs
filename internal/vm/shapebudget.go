package vm

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"unsafe"
	"weak"
)

// The tree's count (shapeTree.count) paces its sweeps, as a collector's
// heap paces its cycles; its cap (maxShapes) is a guard against a runaway
// that no program whose live layouts fit comes near. Each transition out of
// a shape holds the shape it leads to (shape.next, shape.more), and each
// shape its parent, so that a tree whose root lives long -- the root a
// prototype's own layout keeps for the objects made on it, a literal's in
// code that lives, the realm's for a literal's keys -- holds every shape
// ever grown from it, live objects of it or none: a sequence of programs,
// each with layouts of its own, filled the tree with the layouts of objects
// long gone.
//
// So the tree's transitions are V8-like: weak once the tree has grown. A
// shape's objects, the caches that remember it, the code compiled for it and
// the shapes grown from it hold it; a transition to it, once the tree has
// been swept, does not. V8's transitions are weak always, the collector
// clearing a transition to a map nothing else reaches; here they are strong
// until the tree has grown -- a weak pointer costs some 0.3 us to make and 7
// ns to follow, where a pointer costs a load, and a program of few layouts
// pays nothing -- and made weak by a sweep (sweepShapes), first at
// firstSweep, then at twice what the last sweep found alive. Each transition
// becomes an entry of the tree's weakEdges, by its shape's address and its
// edge, which holds the shape it leads to weakly, and the count becomes the
// shapes the walk found. A shape no object, cache or code holds is then the
// collector's, and is out of the count at the next sweep. A transition
// followed again (child) holds its shape strongly again, so that a layout in
// use keeps its identity and leaves the sweep's map. A sweep needs a
// collection to have run since the last, or it would find nothing new to
// free: until one has, the tree grows on. The tree learns of the collection
// from a cleanup the collector runs (sweepMark, shapeTree.swept), not by
// asking a weak pointer, which keeps what it gives alive through a cycle it
// is asked in while the collector marks.
//
// The tree refuses no shape for its count short of the runaway's cap: one
// object, or the next objects of one layout, have a layout of their own
// only where their own keys call for it (maxShapeDepth, maxShapeFanout,
// maxRootFanout, fastPropertiesSoftLimit), as in V8, and ShapeStats counts
// each. Its cap had been 65,536 shapes and a bound every object met: once
// full, every object the runtime made had a layout of its own, which no
// cache kept, until a collection and a sweep made room -- for good where
// the check of the collection kept itself alive (sweepMark), and between
// two collections where caches and code held most of the tree, as Web
// Tooling's tools in one runtime held 54,000 to 62,000 shapes.
//
// The walk starts from the roots: the tree's own (shapeTree.root, its poly
// root) and those it was told of as they grew their first transition
// (noteRoot), held weakly. A root no transition leaves holds no shape but
// itself, and is in the count only until the code that made it stops
// running (settleSites).
//
// The first ordinary object made on a prototype keeps it in its table, of a
// layout of the runtime's for such objects (polyproto.go), most
// prototypes made and dropped being of one object each; where it cannot --
// a prototype of a layout of its own, or in no tree -- it joins no tree: its
// layout is its own (firstRoot). A constructor's root is counted as its first
// object is given a property, and kept on the prototype's own layout
// (keptCtorRoot). A literal site's root, made in a few instructions of the
// interpreter's loop, is counted only until code stops running
// (settleSites): what it holds is no shape but those grown from it, and it
// lives no longer than the code it is of, or an object made from it.

// protoRoots is what the own layout of an object that is another's prototype
// keeps of the objects it is the prototype of: the roots they start from,
// one for each class (rootFor) and one for the objects constructions make
// (keptCtorRoot), as V8's prototype info keeps Object.create's map -- the
// first made, most often the only one, then the rest. The first root is
// the layout's (shape.protoRoot, which its parent field holds), which is
// what most prototypes have; the rest of the roots are on its side
// (shapeSide.roots), which a prototype's layout has only once a second is
// kept.

// shapeBudget is how many shapes have grown from the roots that hold it: a
// realm's roots for literals' keys (literalRoots) or a program's
// (programSites), which are let go and made anew past literalShapes and
// programShapes, so that what keys a program makes up under them is
// bounded. The tree's count is the tree's own (sweepShapes).
type shapeBudget struct{ n int }

// shapeEdgeKey is an entry of a tree's weak transitions (weakEdges): the
// address of the shape the transition leaves and the edge's word. The
// address is no pointer, so that the entry does not hold the shape; the
// shape the entry leads to does, as its parent, so that while the entry's
// weak pointer gives a shape the address is that shape's parent's, and once
// the parent is collected the entry gives none.
type shapeEdgeKey struct {
	from uintptr
	edge uint64
}

// sweepMark is what a sweep makes and drops, with a cleanup that sets the
// tree's swept once a collection has found it unreachable. It is larger
// than the allocator's tiny objects, which share a block with others, and
// whose cleanups wait for them. It had been held by a weak pointer, asked
// at each shape made past sweepAt whether a collection had cleared it; but
// a weak pointer asked while the collector marks shades what it gives, so
// that it lives through that cycle. A full tree asks at every object it
// makes, in every cycle's marking: the mark lived through each, the tree
// was never swept again, and every object after it had a layout of its
// own, which no cache kept -- Web Tooling's esprima, its Scanner's and its
// tokens' caches missing at each, ran four times as long in two whole-suite
// processes out of three.
type sweepMark [3]*byte

// lentKey is, in nextKey with no next, a shape whose first transition was
// made weak by a sweep: the shape it led to may live and hold the room past
// the shape's keys in their array, so that no transition after it extends
// them in place (extendKeys).
const lentKey = ^Atom(0)

// ctorRootClass is the rootClass of a constructor's root (ctorRoot,
// keptCtorRoot): no object's class, so that no class's root kept on the
// same layout is taken for it (rootFor, rootIn).
const ctorRootClass = ClassCursor + 1

// rootAt is the root at position i of the roots ps keeps, or nil past the
// last.
func rootAt[_ any](ps *shape, i int) *shape {
	if i == 0 {
		return ps.protoRoot()
	}
	if ps.side == nil || i > len(ps.side.roots) {
		return nil
	}
	return ps.side.roots[i-1]
}

// setRoot makes s the root at position at of the roots ps keeps, or, for
// at -1, adds it.
//
//go:noinline
func setRoot[_ any](ps *shape, at int, s *shape) {
	switch {
	case at == 0 || at < 0 && ps.protoRoot() == nil:
		ps.parent = s // protoRoot
	case at > 0:
		ps.side.roots[at-1] = s
	case ps.side == nil:
		ps.side = &shapeSide{roots: append(make([]*shape, 0, 2), s)}
	default:
		ps.side.roots = append(ps.side.roots, s)
	}
}

// chargeShape counts a shape just made in t with prototype p, which it marks
// as met. One grown from a literal's root is chargeChild's.
//
//go:noinline
func chargeShape[_ any](t *shapeTree, p *Object) {
	t.count++
	t.settled++
	t.stats.High = max(t.stats.High, t.count)
	if p != nil {
		p.flags |= objProtoMet
	}
}

// chargeChild is chargeShape for c, a shape just grown from s, which counts
// it too against the budget s has of its root (shapeBudget), as each shape
// grown from such a root takes it from its parent: asked of the root, by a
// walk up the chain, each of a literal's shapes would pay for its depth, up
// to maxShapeDepth, and the shapes of one object the square of it.
//
//go:noinline
func chargeChild[_ any](s, c *shape) {
	if b := s.budget; b != nil {
		c.budget = b
		b.n++
	}
	chargeShape[struct{}](s.tree, s.proto)
}

// noteRoot tells t of s, a root about to grow its first transition -- or
// its first since a sweep made the others weak -- for the sweep to walk from
// (sweepShapes), held weakly: what holds the root is what made it, a
// prototype's layout, a literal's cache, a constructor's code. A root told
// twice is walked once.
//
//go:noinline
func noteRoot[_ any](t *shapeTree, s *shape) {
	if len(t.rootsAt) >= t.rootsRoom {
		t.rootsAt = liveRoots[struct{}](t, nil)
		t.rootsRoom = max(256, 2*len(t.rootsAt))
	}
	t.rootsAt = append(t.rootsAt, weak.Make(s))
}

// liveRoots is the roots t was told of that are still alive, each once,
// visit called with each if not nil.
func liveRoots[_ any](t *shapeTree, visit func(*shape)) []weak.Pointer[shape] {
	seen := make(map[*shape]bool, len(t.rootsAt))
	kept := t.rootsAt[:0]
	for _, w := range t.rootsAt {
		s := w.Value()
		if s == nil || seen[s] {
			continue
		}
		seen[s] = true
		kept = append(kept, w)
		if visit != nil {
			visit(s)
		}
	}
	clear(t.rootsAt[len(kept):])
	return kept
}

// firstRoot is rootIn's for the first ordinary object made with p as its
// prototype, which marks p as met: a layout of the object's own (unique), in
// no tree, which a cache may remember, changed in place as the object is
// given properties until one does, as any layout of an object's own is. An
// object used as the prototype of one object alone -- a scope's in a chain
// of Object.create's, the __proto__ of an object literal, a fresh object
// given to setPrototypeOf -- had had its layout made its own, a root and a
// shape for each property its one object was given, three to five
// allocations where main made none, and as many shapes counted until it was
// collected; now its object makes one. It had been a loose template, which
// the object copied as it was given its first property, two allocations, and
// whose layout no cache could remember: a read of such an object, a
// singleton made on a prototype of its own, was a dictionary's, a lookup in
// its table each time, and code compiled for the read left native code at
// it -- four to fifteen times main's time with the JIT, twice without.
// While the realm is being made, each object's layout is its own too, and p
// is not marked. An object of another class -- the first closure a runtime
// makes on Function.prototype, an array -- starts from the prototype's root
// from the first: rootIn asks firstRoot only for an ordinary object.
//
//go:noinline
func firstRoot[_ any](_ Class, p *Object) *shape {
	var t *shapeTree
	if s := p.shape; s != nil {
		t = s.tree
	}
	if t == nil || !t.building {
		p.flags |= objProtoMet
	}
	return newUniqueShape(t, p, nil, nil)
}

// takeShape reports whether t has room for one more shape, of prototype p,
// counting it if so (chargeShape).
//
//go:noinline
func takeShape[_ any](t *shapeTree, p *Object) bool {
	if t.count >= t.sweepAt && !shapeRoom[struct{}](t) {
		return false
	}
	chargeShape[struct{}](t, p)
	return true
}

// shapeRoom reports whether t, its count at the one its next sweep is due
// at, has room for another shape: it is swept first if a collection has run
// since it last was (sweepShapes, swept), as one that ran none would find
// nothing the last did not.
//
//go:noinline
func shapeRoom[_ any](t *shapeTree) bool {
	if c := t.swept; c == nil || c.Load() {
		sweepShapes[struct{}](t)
	}
	if t.count < maxShapes {
		return true
	}
	// An object that will have a layout of its own for no reason of its
	// own: the tree is full.
	t.stats.Full++
	return false
}

// sweepShapes makes t's transitions weak and counts its shapes anew: those
// the walk from its roots finds, along transitions that hold their shapes
// and from the shapes its weak transitions still give, each of which is
// found once, from its one parent. Each transition the walk follows that
// holds its shape becomes an entry of weakEdges, and its shape's own
// pointers to it are cleared; an entry whose shape has been collected is
// dropped. A first transition's shape may extend its parent's keys in place
// (extendKeys), so that its parent is marked lent (lentKey). A constructor's
// root that is not its prototype's kept one may have a first transition to a
// shape of the kept root's (ctorChild): it is dropped, not made weak, as the
// shape's parent is the kept root, and the next of the root's objects take
// it again from there.
//
//go:noinline
func sweepShapes[_ any](t *shapeTree) {
	t.stats.High = max(t.stats.High, t.count)
	var stack []*shape
	for k, w := range t.weakEdges {
		if c := w.Value(); c != nil {
			stack = append(stack, c)
		} else {
			delete(t.weakEdges, k)
		}
	}
	seen := map[*shape]bool{}
	root := func(s *shape) {
		if s != nil && !seen[s] {
			seen[s] = true
			stack = append(stack, s)
		}
	}
	for _, s := range t.roots {
		root(s)
	}
	root(t.poly)
	t.rootsAt = liveRoots[struct{}](t, root)
	t.rootsRoom = max(256, 2*len(t.rootsAt))
	if t.weakEdges == nil {
		t.weakEdges = map[shapeEdgeKey]weak.Pointer[shape]{}
	}
	n := 0
	for len(stack) != 0 {
		s := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		n++
		from := uintptr(unsafe.Pointer(s))
		if c := s.next; c != nil {
			if c.parent == s {
				t.weakEdges[shapeEdgeKey{from, s.nextEdge().word()}] = weak.Make(c)
				stack = append(stack, c)
			}
			s.next, s.nextKey, s.nextFlags = nil, lentKey, 0
		}
		for w, c := range s.more {
			t.weakEdges[shapeEdgeKey{from, w}] = weak.Make(c)
			stack = append(stack, c)
		}
		s.more = nil
	}
	t.count, t.settled = n, n
	t.stats.Sweeps++
	t.stats.Live = n
	// The next sweep is due at twice what lives: a tree whose shapes live
	// is swept as often for each shape made, however many there are.
	t.sweepAt = min(max(2*n, firstSweep), maxShapes)
	// The realm's caches of the sites that gave up their own hold a
	// bounded number of shapes, as many as their entries: emptied once the
	// interpreter is between instructions (sweepStaleSlots), so that the
	// shapes only they held go at the next collection.
	t.cachesStale = true
	t.sweeps++
	swept := new(atomic.Bool)
	runtime.AddCleanup(new(sweepMark), func(b *atomic.Bool) { b.Store(true) }, swept)
	t.swept = swept
}

// shapeCachesLetGo empties, after a sweep, the realm's caches of the sites
// that gave up their own -- its shared reads, its deep additions and the in
// operator's answers -- so that the shapes only their entries hold, as many
// as the entries, go at the next collection. They are emptied in place: code
// compiled for the in operator keeps the address of the realm's has cache.
//
//go:noinline
func shapeCachesLetGo[_ any](r *Runtime) {
	r.shapes.cachesStale = false
	if c := r.shared; c != nil {
		clear(c[:])
	}
	if c := r.deep; c != nil {
		clear(c[:])
	}
	if c := r.has; c != nil {
		clear(c[:])
	}
}

// weakChild is the shape the weak transition of s by e gives, nil for none,
// which then holds it again as a transition of s (child).
//
//go:noinline
func weakChild[_ any](s *shape, e shapeEdge) *shape {
	t := s.tree
	k := shapeEdgeKey{uintptr(unsafe.Pointer(s)), e.word()}
	w, ok := t.weakEdges[k]
	if !ok {
		return nil
	}
	delete(t.weakEdges, k)
	c := w.Value()
	if c == nil {
		return nil
	}
	if s.next == nil {
		s.setNext(c, e)
	} else {
		if s.more == nil {
			s.more = map[uint64]*shape{}
		}
		s.more[e.word()] = c
	}
	return c
}

// settleSites takes the literals' roots made since it last did, which the
// tree's count alone can say a site made, back out of the count. The count
// bounds what keys a program makes up can grow, where nothing but the tree
// holds it. A root is no such thing: there is one for each literal of the
// code that lives, which holds it, or for each object made from it. Each run
// of a program has its literals' roots anew: counted for good, or against
// the realm's Object.prototype, they filled the tree in some tens of
// thousands of runs, and the shapes after them had no room.
//
//go:noinline
func settleSites[_ any](r *Runtime) {
	t := r.shapes
	t.count = t.settled
}

// keptCtorRoot is the root kept on the own layout of the prototype of s, a
// constructor's root (ctorRoot), for the objects constructions make with it:
// s itself, kept and counted, if none is yet. A constructor's root is kept
// so as its first object is given a property, and is in the tree only then:
// one that constructs with another prototype, or for a new.target of
// another -- a base class's, as each subclass's super() or Reflect.construct
// makes them, as V8 keeps a map for each new.target (GetDerivedMap) -- or one
// given another prototype, starts again from a root of its own, whose
// objects grow from the prototype's kept one, which the prototype had met
// before: a root made anew for each had made each object's layout new.
//
//go:noinline
func keptCtorRoot[_ any](s *shape) *shape {
	t, ps := s.tree, s.proto.ownLayout()
	for i := 0; ; i++ {
		k := rootAt[struct{}](ps, i)
		if k == nil {
			break
		}
		if k.rootClass == ctorRootClass && k.tree == t {
			return k
		}
	}
	if takeShape[struct{}](t, s.proto) {
		setRoot[struct{}](ps, -1, s)
	}
	// Else no room to keep it, and its objects' layouts are their own
	// (child).
	return s
}

// ctorChild is child for s, a constructor's root: where s is not its
// prototype's kept one (keptCtorRoot), the kept one's child for e, which
// s's objects take, as its first transition, so that the next of them
// follow it as they would s's own, and true. Its parent is the kept root:
// the layouts are alike, s's having no keys.
//
//go:noinline
func ctorChild[_ any](s *shape, e shapeEdge) (*shape, bool) {
	k := keptCtorRoot[struct{}](s)
	if k == s {
		return nil, false
	}
	c := k.child(e)
	if c != nil && s.next == nil {
		s.setNext(c, e)
	}
	return c, true
}

// classProto gives ctor, a class constructor made a moment ago and so of a
// shared layout of Function.prototype's, parent as its prototype (static
// inheritance; linkClass). The first class made to extend parent is given a
// layout of its own (setProto), and parent is marked as met; those made
// after it take the layout reached from the root kept on parent's own layout
// for functions by the keys ctor has, as V8's prototype transitions give a
// map's objects one map for each new prototype: a subclass made by each call
// of a mixin or a factory, which had had a layout of its own made for each,
// a shape and a copy of its keys, shares one with the others. linkClass so
// gives the class's prototype object its parent's prototype too: a
// subclass made by each call had had a layout of its own made for its
// prototype, on which an object then made could not keep the prototype in
// its table (polyproto.go), as on a prototype of a layout no other has.
//
//go:noinline
func classProto[_ any](ctor, parent *Object) {
	s := ctor.shape
	if s == nil || s.unique || s.loose || s.tree == nil || s.tree.building || s.proto == parent ||
		parent.flags&objProtoMet == 0 || !shapeClass(ctor.class) || ctor.flags&objPolyProto != 0 {
		parent.flags |= objProtoMet
		ctor.setProto(parent)
		return
	}
	c := rootIn(nil, ctor.class, parent)
	for i := int32(0); c != nil && !c.unique && !c.loose && c.tree != nil && i < s.n; i++ {
		c = c.child(shapeEdge(s.keys[i]))
	}
	if c == nil || c.unique || c.loose || c.tree == nil || c.n != s.n {
		ctor.setProto(parent)
		return
	}
	s.protoChanged()
	ctor.shape = c
	if c.index == nil && int(ctor.valn) > linearScanLimit {
		ctor.buildIndex()
	}
	if verifyShapes {
		checkShape(ctor)
	}
}

// infoOf is the protoInfo of s, nil if s is nil or has none.
func infoOf[_ any](s *shape) *protoInfo {
	if s == nil || s.side == nil {
		return nil
	}
	return s.side.info
}

// sideOf is the side of s, made if it has none.
func sideOf[_ any](s *shape) *shapeSide {
	if s.side == nil {
		s.side = &shapeSide{}
	}
	return s.side
}

// keepForIn keeps c, the keys a for-in loop visits on an object of
// layout s, on s's side (shapeKeys).
//
//go:noinline
func keepForIn[_ any](s *shape, c *forInKeys) {
	sideOf[struct{}](s).forIn = c
}

// newProtoInfo is a protoInfo, of a new valid cell, kept on s's side for
// the object of layout s, a prototype (chainCell).
//
//go:noinline
func newProtoInfo[_ any](s *shape) *protoInfo {
	info := &protoInfo{cell: &protoCell{valid: true}}
	sideOf[struct{}](s).info = info
	return info
}

// passSide gives ns, a new identity for the layout of a prototype whose
// layout was s, what goes with the layout: the roots of the objects it is
// the prototype of, their budget, and its side, which holds the rest of
// the roots and the prototype's cell and users. s is no object's layout
// after it, and its side is ns's alone: what a cache keeps of s is only
// compared, never asked for its side.
//
//go:noinline
func passSide[_ any](ns, s *shape) {
	ns.parent, ns.budget = s.protoRoot(), s.budget
	ns.side, s.side = s.side, nil
}

// ShapeStats is what a runtime's tree of object layouts has done: the
// objects it gave a layout of their own, by why, and its sweeps and
// counts. An object given a layout of its own shares none with the
// objects made alike, so that every cache that meets them misses: one
// whose own keys or their order called for it -- a chain of keys past
// what a layout holds, a layout with too many ways out, a table of keys
// stored by a program's own names -- is the program's; but one
// given its own because the tree was full is every object the runtime
// makes from then on, whatever it is.
type ShapeStats struct {
	// Full is the objects given a layout of their own because the tree
	// was full.
	Full int
	// Depth is those given one for having more properties than a shared
	// layout holds (maxShapeDepth), Fanout those that would have taken
	// a transition out of a layout that has the most it may (maxShapeFanout,
	// maxRootFanout), and Dictionary those a keyed store made a table of
	// keys (fastPropertiesSoftLimit).
	Depth, Fanout, Dictionary int
	// Sweeps is the tree's sweeps (sweepShapes), Live what the last found
	// alive, and High the most shapes the tree has counted.
	Sweeps, Live, High int
}

// ShapeStats is what r's tree of object layouts has done (ShapeStats).
func (r *Runtime) ShapeStats() ShapeStats {
	if r.shapes == nil {
		return ShapeStats{}
	}
	st := *r.shapes.stats
	st.High = max(st.High, r.shapes.count)
	return st
}

// String is s as the benchmark runners print it.
func (s ShapeStats) String() string {
	return fmt.Sprintf("%d objects given a layout of their own by a full tree; by their own: %d too deep, %d past a fanout, %d dictionaries; %d sweeps, %d live at the last, %d at most",
		s.Full, s.Depth, s.Fanout, s.Dictionary, s.Sweeps, s.Live, s.High)
}

// ShapeModel is what r's tree holds against what it would hold were its
// layouts shared by what they are: held is the shapes a walk from the tree's
// roots finds, along its transitions and the weak ones whose shapes live,
// and layouts how many of them differ by their prototype and their named
// keys, with their attributes, in order -- an index key named no layout. A
// tree held several times its layouts repeats them -- the same keys from
// roots of their own, index keys in layouts -- which no answer shows and
// every sweep walks: Web Tooling's tools in one runtime held 49,400 shapes
// after loading, of 27,900 layouts, 16,000 named. It walks the whole tree:
// for a host's report or a test, not a program's path.
func (r *Runtime) ShapeModel() (held, layouts int) {
	t := r.shapes
	if t == nil {
		return 0, 0
	}
	weakKids := map[uintptr][]*shape{}
	for k, w := range t.weakEdges {
		if c := w.Value(); c != nil {
			weakKids[k.from] = append(weakKids[k.from], c)
		}
	}
	type item struct {
		s *shape
		h uint64
	}
	seen := map[*shape]bool{}
	named := map[uint64]bool{}
	var stack []item
	push := func(s *shape) {
		if s != nil && !seen[s] {
			seen[s] = true
			stack = append(stack, item{s, uint64(uintptr(unsafe.Pointer(s.proto)))*0x9e3779b97f4a7c15 + 1})
		}
	}
	for _, s := range t.roots {
		push(s)
	}
	push(t.poly)
	for _, w := range t.rootsAt {
		push(w.Value())
	}
	for len(stack) != 0 {
		it := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		held++
		named[it.h] = true
		child := func(c *shape) {
			if seen[c] || c.parent != it.s {
				return
			}
			seen[c] = true
			h := it.h
			if !c.key.IsIndex() {
				h = (h^uint64(c.key)<<8^uint64(c.flags))*0x100000001b3 + 0x9e3779b97f4a7c15
			}
			stack = append(stack, item{c, h})
		}
		if c := it.s.next; c != nil {
			child(c)
		}
		for _, c := range it.s.more {
			child(c)
		}
		for _, c := range weakKids[uintptr(unsafe.Pointer(it.s))] {
			child(c)
		}
	}
	return held, len(named)
}
