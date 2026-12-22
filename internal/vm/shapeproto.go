package vm

import "unsafe"

// protoTransition gives o, of shared layout s, the shared layout of
// prototype p with s's keys, attributes and positions, and reports whether
// it did: the one reached from the root of o's class and p (rootFor) by
// s's edges, each a key with its attributes (shapeEdge), in s's order --
// the layout an object of o's class made on p (Object.create of a
// prototype objects were made on) has once given the same keys the same
// way. Its positions are s's, so that o's values stay where they are.
//
// Objects given one prototype by setPrototypeOf or __proto__ after they
// were built, of a few layouts, then share a few layouts, where each had
// been given one of its own, with a copy of its keys, which every cache
// met anew.
//
// It does not where the tree will not hold the layouts -- full, too deep,
// past a fanout -- nor for a layout that is not a tree's to share: a unique
// one, a loose one, one made while the realm is, or the layout of an
// object that keeps its prototype in its table (objPolyProto) or the
// global bindings (objGlobalBindings). Nor for the first object given p,
// which marks p met, as the first object made on p is given a layout of
// its own (firstRoot), nor where p's objects start from no root of the
// tree's: setProto then gives o one of its own, as it did every such
// object.
//
//go:noinline
func protoTransition[_ any](o *Object, s *shape, p *Object) bool {
	if s.unique || s.loose || s.tree == nil || s.tree.building || p == nil ||
		o.flags&(objPolyProto|objGlobalBindings) != 0 {
		return false
	}
	if p.flags&objProtoMet == 0 {
		// The first object given p: one of a kind, most often, as the
		// first object made on a prototype is (firstRoot).
		p.flags |= objProtoMet
		return false
	}
	root := rootFor(o.class, p)
	if root == nil || root.unique || root.loose || root.tree != s.tree || root.n != 0 {
		return false
	}
	c := root
	for i := int32(0); c != nil && i < s.n; i++ {
		// child follows a transition the tree holds, or a weak one, or
		// grows one; it moves past a layout a sweep dropped to the one the
		// tree holds for its keys (canonicalShape).
		c = c.child(shapeEdge(s.keys[i]))
	}
	if c == nil {
		return false
	}
	if verifyShapes || shapeCheck {
		checkProtoTransition[struct{}](s, p, root, c)
	}
	// s is shared, so no chain's cell rests on it (protoChanged): a cell
	// is kept only on a prototype's own layout (chainCell).
	o.shape = c
	o.noteApart(apartMoved)
	if c.index == nil && int(o.valn) > linearScanLimit {
		// The objects of c all have this layout, so the index built from
		// this one is theirs.
		o.buildIndex()
	}
	if verifyShapes {
		checkShape(o)
	}
	return true
}

// checkProtoTransition panics unless c, the layout protoTransition gave an
// object of layout s for prototype p, is shared, of prototype p, has s's
// keys with s's attributes at s's positions, and is the layout the tree
// holds from root by those keys: each layout on the way the transition
// its parent holds, or holds weakly, by its key -- what an object built
// on p with those keys reaches.
//
//go:noinline
func checkProtoTransition[_ any](s *shape, p *Object, root, c *shape) {
	if c.unique || c.loose || c.proto != p || c.n != s.n || c.tree != s.tree {
		panic("vm: a prototype's transition made a layout of another kind")
	}
	for i := range s.n {
		if c.keys[i] != s.keys[i] {
			panic("vm: a prototype's transition moved a key or changed its attributes")
		}
	}
	a := c
	for i := s.n - 1; i >= 0; i-- {
		e := shapeEdge(s.keys[i])
		q := a.parent
		if q == nil || a.n != i+1 || (shapeEdge{a.key, a.flags}) != e || a.marks&shapeDropped != 0 {
			panic("vm: a prototype's transition left the path of its keys")
		}
		if !holdsTransition[struct{}](q, e, a) {
			panic("vm: a prototype's transition is not the tree's layout for its keys")
		}
		a = q
	}
	if a != root {
		panic("vm: a prototype's transition grew from another root")
	}
}

// holdsTransition reports whether s's transition by e, held or weak, is c,
// without holding a weak one again (weakChild).
func holdsTransition[_ any](s *shape, e shapeEdge, c *shape) bool {
	if s.next != nil && s.nextEdge() == e {
		return s.next == c
	}
	if s.more[e.word()] == c {
		return true
	}
	if t := s.tree; t != nil {
		if w, ok := t.weakEdges[shapeEdgeKey{uintptr(unsafe.Pointer(s)), e.word()}]; ok {
			return w.Value() == c
		}
	}
	return false
}
