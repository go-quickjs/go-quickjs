package vm

import (
	"fmt"
	"maps"
	"math/bits"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A tree of layouts grows with the keys a program gives its objects, and holds
// none of them: a transition out of a layout, held as its first (next) or past
// it (more), keeps nothing alive. What keeps a layout is its objects, the
// caches that remember it for as long as they do, the code compiled for it,
// and the layouts grown from it, each of which names its parent. A layout that
// nothing keeps is found dead by a major collection of the engine's heap,
// which takes it out of its parent (letGoSome) and of the tree's count. Until
// one has, a transition finds it, and an object made meanwhile takes it again.
// So the tree needs no bound of its own, nor a walk of what it holds: a layout
// that lives is some object's, and one that does not is bytes the heap has
// counted (shapeNumbered), as it counts all that brings a collection on, or a
// memory limit.
//
// One object, or the next objects of one layout, have a layout of their own
// where their own keys call for it alone (maxShapeDepth, maxShapeFanout,
// fastPropertiesSoftLimit), and ShapeStats counts each. A layout's fanout counts
// its transitions to layouts something remembers -- a cache, code or a program
// (keptOut) -- that live: those that only their objects hold never fill it.
//
// The first ordinary object made on a prototype keeps it in its table, of a
// layout of the runtime's for such objects (polyproto.go), most
// prototypes made and dropped being of one object each; where it cannot --
// a prototype of a layout of its own, or in no tree -- it joins no tree: its
// layout is its own (firstRoot). A constructor's root is kept on the prototype's
// own layout as its first object is given a property (keptCtorRoot).

// protoRoots is what the own layout of an object that is another's prototype
// keeps of the objects it is the prototype of: the roots they start from,
// one for each class (rootFor) and one for the objects constructions make
// (keptCtorRoot), as V8's prototype info keeps Object.create's map -- the
// first made, most often the only one, then the rest. The first root is
// the layout's (shape.protoRoot, which its parent field holds), which is
// what most prototypes have; the rest of the roots are on its side
// (shapeSide.roots), which a prototype's layout has only once a second is
// kept.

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
// at -1, adds it. Its caller tells the collector of ps (keyTold).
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
func (r *Runtime) firstRoot(_ Class, p Object) *shape {
	var t *shapeTree
	if s := r.objShape(p); s != nil {
		t = s.tree
	}
	if t == nil || !t.building {
		r.objAddFlags(p, objProtoMet)
	}
	return newUniqueShape(t, p, nil, nil)
}

// countKept counts s, remembered from now on by a cache, code or a program,
// against its parent's fanout (keptOut); killRecord takes it out again as it
// dies.
//
//go:noinline
func countKept[_ any](s *shape) {
	if p := s.parent; p != nil && !s.unique && !s.loose {
		p.keptOut++
	}
}

// letGoAtOnce is how many of the layouts that have died a collection takes out of
// their parents' transitions where it may leave the rest to the next
// (heap.LetsGoLate): a millisecond's work.
const letGoAtOnce = 8192

// letGoSome takes layouts that have died out of the transitions of the layouts
// they grew from. It is called as each collection ends, a major one that found
// them dead, and their tables, of so many bytes, and the minor ones after it.
//
// Of very many, where few layouts live, all go at once, by what lives
// (keepLiving). Else a mark in steps leaves all but letGoAtOnce to the minor
// collections, so that a script that drops a million layouts at once does not
// stand still for them: who follows a transition asks whether its layout has
// died (moreAt), and one made again takes its place. The heap tells Go's pace
// of them once the last has gone.
func (t *shapeTree) letGoSome(h *heap.Heap, tables uint64) {
	left, late := 0, h.LetsGoLate()
	if n := len(t.gone); n > letGoAtOnce {
		few := letGoAtOnce
		if !late {
			few = max(few, n/8) // the most for which that is less than n deletes, whatever they grew from
		}
		if t.keepLiving(few) {
			clear(t.gone)
			t.gone = t.gone[:0]
		} else if late {
			left = n - letGoAtOnce
		}
	}
	for _, c := range t.gone[left:] {
		if c.parent.stays(h) {
			c.parent.letGo(c)
		}
	}
	clear(t.gone[left:])
	died := t.goneNew
	if t.gone, t.goneNew = t.gone[:left], 0; left != 0 {
		if died != 0 {
			h.HeldStill(uint64(died)*shapeBytes + tables)
		}
		return
	}
	h.HeldNoMore()
	if cap(t.gone) > letGoAtOnce {
		t.gone = nil
	}
}

// keepLiving takes every layout that has died out of the transitions of those that
// live, where at most few live, and reports whether so few do; where more do it has
// changed nothing. To take a million out one at a time is a million deletes out of a
// map, however few it is left with: a layout most of whose transitions lead to dead
// ones has a map made anew of those that live, which the table of layouts has. So what
// it does goes by how many live, but for the table's length.
//
// Nothing holds a map that it replaces. The runtime's goroutine alone reads one, and
// goes through none over a point where it may collect; what is compiled on another
// has been told its layouts before. Native code follows a layout's first transition
// (next) by itself, and none past it. And a layout is given its number, which puts it
// into the table, before it is a transition: none made since the marking is missed.
//
//go:noinline
func (t *shapeTree) keepLiving(few int) bool {
	table, n := t.rt.shapeTable, 0
	for _, s := range table {
		if s != nil {
			if n++; n > few {
				return false
			}
		}
	}
	kept := map[*shape]int{} // how many past the first live
	for _, s := range table {
		if s.pastFirst() {
			kept[s.parent]++
		}
	}
	anew := map[*shape]map[uint64]*shape{}
	for _, s := range table {
		if s == nil || len(s.more) == kept[s] {
			continue
		}
		if s.side != nil && s.side.rec != nil && s.side.rec.recordDead {
			s.side.rec = nil
		}
		if n := kept[s]; n > len(s.more)/2 {
			maps.DeleteFunc(s.more, func(_ uint64, c *shape) bool { return c.recordDead })
		} else if n != 0 {
			anew[s] = make(map[uint64]*shape, n)
		} else {
			s.more, s.moreRoom = nil, 0
		}
	}
	if len(anew) != 0 {
		for _, s := range table {
			if s.pastFirst() {
				if more := anew[s.parent]; more != nil {
					more[shapeEdge{s.key, s.flags}.word()] = s
				}
			}
		}
	}
	for s, more := range anew {
		s.more, s.moreRoom = more, uint8(bits.Len(uint(len(more))))
	}
	return true
}

// pastFirst reports whether s, if it is any, is among its parent's transitions past
// the first.
func (s *shape) pastFirst() bool {
	return s != nil && s.parent != nil && len(s.parent.more) != 0 && s.parent.more[shapeEdge{s.key, s.flags}.word()] == s
}

// letGo takes c, a layout grown from s that has died, out of s's transitions past
// the first.
//
//go:noinline
func (s *shape) letGo(c *shape) {
	e := shapeEdge{c.key, c.flags}
	if s.more[e.word()] != c {
		return
	}
	if delete(s.more, e.word()); e == recordEdge {
		s.side.rec = nil
	}
	// A map keeps the room it once had: it is made anew once it holds an
	// eighth of what it held at most.
	if n := len(s.more); n == 0 {
		s.more, s.moreRoom = nil, 0
	} else if room := bits.Len(uint(n)); room+3 < int(s.moreRoom) {
		s.more, s.moreRoom = maps.Clone(s.more), uint8(room)
	}
}

// rememberSlow is remember where s is not yet kept.
//
//go:noinline
func rememberSlow[_ any](s *shape) {
	if s.marks&shapeProgram == 0 {
		countKept[struct{}](s)
	}
	s.marks |= shapeSeen
}

// markProgramSlow is markProgram's first marking of s.
//
//go:noinline
func markProgramSlow[_ any](s *shape) {
	if s.unique || s.loose {
		return
	}
	if s.marks&shapeSeen == 0 {
		countKept[struct{}](s)
	}
	s.marks |= shapeProgram
}

// transitionTo is the transition out of s by e, or nil.
func (s *shape) transitionTo(e shapeEdge) *shape {
	if s.next != nil && s.nextEdge() == e {
		return s.next
	}
	return s.moreAt(e.word())
}

// takeAgain makes c, the transition out of s by e past its first, the first
// where that has died (shape.next).
//
//go:noinline
func (s *shape) takeAgain(c *shape, e shapeEdge) {
	if delete(s.more, e.word()); e == recordEdge {
		s.side.rec = nil
	}
	s.setNext(c, e)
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
	t, ps := s.tree, s.tree.rt.ownLayout(s.proto)
	for i := 0; ; i++ {
		k := rootAt[struct{}](ps, i)
		if k == nil {
			break
		}
		if k.rootClass == ctorRootClass && k.tree == t {
			return k
		}
	}
	setRoot[struct{}](ps, -1, s)
	t.rt.objAddFlags(s.proto, objProtoMet)
	t.rt.keyTold(ps)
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
	if s.apart && !k.apart && s.tree != nil && s.tree.rt != nil {
		s.tree.rt.markApart(k, apartMoved)
	}
	c := k.child(e)
	if c != nil && s.next == nil {
		s.setNext(c, e)
	}
	return c, true
}

//go:noinline
func (r *Runtime) classProto(ctor, parent Object) {
	r.objSetProto(ctor, parent)
	r.objAddFlags(parent, objProtoMet)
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
func keepForIn[_ any](r *Runtime, s *shape, c *forInKeys) {
	sideOf[struct{}](s).forIn = c
	if s.recordID != 0 {
		r.heap.TouchRecord(heap.RecordShape, s.recordID)
	}
}

// newProtoInfo is a protoInfo, of a new valid cell, kept on s's side for
// the object of layout s, a prototype (chainCell).
//
//go:noinline
func (r *Runtime) newProtoInfo(s *shape) *protoInfo {
	info := &protoInfo{rt: r, cell: &protoCell{valid: true}}
	sideOf[struct{}](s).info = info
	return info
}

// passSide gives ns, a new identity for the layout of a prototype whose
// layout was s, what goes with the layout: the roots of the objects it is
// the prototype of, and its side, which holds the rest of the roots and the
// prototype's cell and users. s is no object's layout after it, and its side
// is ns's alone: what a cache keeps of s is only compared, never asked for
// its side.
//
//go:noinline
func passSide[_ any](ns, s *shape) {
	ns.parent = s.protoRoot()
	ns.side, s.side = s.side, nil
}

// ShapeStats is what a runtime's tree of object layouts has done: the
// objects it gave a layout of their own, by why, and how many layouts live. An
// object given a layout of its own shares none with the objects made alike, so
// that every cache that meets them misses.
type ShapeStats struct {
	// Depth is the objects given a layout of their own for having more
	// properties than a shared layout holds (maxShapeDepth), Fanout those that
	// would have taken a transition out of a layout that has the most it may
	// (maxShapeFanout), and Dictionary those a keyed store made a table of
	// keys (fastPropertiesSoftLimit).
	Depth, Fanout, Dictionary int
	// Made is the shared layouts made, Held those there are, of which some may
	// be dead that no collection has found so yet, and High the most of them.
	Made, Held, High int
	// Live is how many shared layouts the last major collection left, Most the
	// most that one has, and LiveBytes what all layouts took then, those of one
	// object too, with their tables of keys.
	Live, Most int
	LiveBytes  uint64
	// Apart is the layouts that came to have an object with its values in a
	// table of its own, where neither they nor one they grew from had one
	// before, by what made it (apartWhy): outgrown, reserved, made, moved.
	Apart [apartWhys]int
}

// ShapeStats is what r's tree of object layouts has done (ShapeStats).
func (r *Runtime) ShapeStats() ShapeStats {
	if r.shapes == nil {
		return ShapeStats{}
	}
	st := *r.shapes.stats
	st.Held = r.shapes.count
	return st
}

// LiveShapes collects, and returns r's ShapeStats, whose Live and LiveBytes are
// what is alive then: for a report, or a test that a program keeps few layouts. It is
// an entry, as the host's own collection is: left alone, the runtime may be collected on
// another goroutine meanwhile.
func (r *Runtime) LiveShapes() ShapeStats {
	g := r.EnterEntry(true, nil)
	defer g.Exit()
	r.GC()
	st := r.ShapeStats()
	g.Complete()
	return st
}

// String is s as the benchmark runners print it.
func (s ShapeStats) String() string {
	return fmt.Sprintf("%d layouts made, %d held at most; %d live at the last collection, of %d KiB, %d at most at one; objects given a layout of their own: %d too deep, %d past a fanout, %d dictionaries; %d with an object's values apart (%d outgrown, %d reserved, %d made, %d moved)",
		s.Made, s.High, s.Live, s.LiveBytes>>10, s.Most, s.Depth, s.Fanout, s.Dictionary,
		s.Apart[0]+s.Apart[1]+s.Apart[2]+s.Apart[3], s.Apart[apartGrown], s.Apart[apartReserved], s.Apart[apartMade], s.Apart[apartMoved])
}

// swept notes what a major collection has left of the layouts.
func (t *shapeTree) swept(r *Runtime) {
	st := t.stats
	st.Live, st.Most = t.count, max(st.Most, t.count)
	st.LiveBytes = uint64(r.heap.RecordCount(heap.RecordShape))*shapeBytes + r.layoutTables.counted
}

// ShapeModel is what r's tree holds against what it would hold were its
// layouts shared by what they are: held is the shared layouts there are, and
// layouts how many of them differ by their prototype and their named keys, with
// their attributes, in order -- an index key named no layout. A tree held several
// times its layouts repeats them -- the same keys from roots of their own, index
// keys in layouts -- which no answer shows: Web Tooling's tools in one runtime
// held 49,400 shapes after loading, of 27,900 layouts, 16,000 named. It looks at
// every layout: for a host's report or a test, not a program's path.
func (r *Runtime) ShapeModel() (held, layouts int) {
	r.BeginUse()
	defer r.EndUse()
	hashes := map[*shape]uint64{}
	named := map[uint64]bool{}
	// A prototype's number, in the order it is met, keys its layouts in place of
	// its reference.
	protos := map[Object]uint64{0: 0}
	for _, s := range r.shapeTable {
		if s == nil || s.tree != r.shapes || s.unique {
			continue
		}
		held++
		// Those it grew from that have no hash yet, the first of them last.
		var grown []*shape
		a := s
		for ; hashes[a] == 0; a = a.parent {
			grown = append(grown, a)
			if a.parent == nil {
				break
			}
		}
		h := hashes[a]
		for i := len(grown) - 1; i >= 0; i-- {
			a := grown[i]
			switch {
			case a.parent == nil:
				p, ok := protos[a.proto]
				if !ok {
					p = uint64(len(protos))
					protos[a.proto] = p
				}
				h = p*0x9e3779b97f4a7c15 + 1
			case !a.key.IsIndex():
				h = (h^uint64(a.key)<<8^uint64(a.flags))*0x100000001b3 + 0x9e3779b97f4a7c15
			}
			hashes[a] = h
		}
		named[h] = true
	}
	return held, len(named)
}
