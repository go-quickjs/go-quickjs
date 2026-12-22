package vm

import (
	"fmt"
	"unsafe"
)

// Where an object's properties are.
//
// An ordinary object is made with room for its first properties' values in
// its own allocation, right after its header (objectRoom), and valp points
// there until they outgrow it: they then move to a table of their own, all
// of them, and valp to it. Every reader follows valp, so either is right to
// it. Compiled code that has compared an object's layout would do without
// that load, if the layout said where the values are, as V8's map says how
// many of an object's properties are in it (Map::GetInObjectProperties).
//
// Ours says it by a promise the engine keeps: a shared layout is apart once
// some object of it may have its values elsewhere than in its own
// allocation, and until then every object of it has them there, or has no
// room at all and no values. Where V8 keeps the first properties in the
// object for good and puts the later ones in a store of their own, so that
// what its map says cannot stop being so, ours can: what gives a layout its
// first object with a table of its own marks it (noteApart).
//
// An object whose values have moved stays so along the transitions it takes,
// and native code takes them for it, which marks nothing. So a layout is
// apart too where one it grew from is (isApart): an object apart at a layout
// marks it, and what it is given next is a child of that layout, or is given
// in Go. A constructor's root that is not the one kept for its prototype has
// transitions to the kept one's layouts (ctorChild), so its mark is the kept
// one's too.
//
// checkApart holds this: at each change of an object's layout in builds with
// the tag quickjs_verify (checkShape), and over the heap where a test or a
// report walks it (apartUnmarked).

// objectRoom is where the room an object carries for its properties' values
// starts, from the object's own address.
const objectRoom = unsafe.Sizeof(Object{})

// apartWhy is what gave a layout its first object with a table apart, for
// the counts (ShapeStats.Apart).
type apartWhy uint8

const (
	// apartGrown: the object outgrew the room it was made with.
	apartGrown apartWhy = iota
	// apartReserved: it was given a table for the many properties it was
	// about to be given (reserveProps).
	apartReserved
	// apartMade: it was made with a table, for more properties than the
	// allocations with room take (newWideLiteral).
	apartMade
	// apartMoved: an object with a table came to the layout other than by a
	// transition from the one it had -- back from a deleted key, to another
	// prototype's, with a property's attributes changed.
	apartMoved
	apartWhys
)

// noteApart marks o's layout, just given it or its table just moved, as
// apart where o's values are in a table of its own.
func (o *Object) noteApart(why apartWhy) {
	if o.flags&objInlineProps == 0 && !o.shape.apart {
		noteApartSlow(o, why)
	}
}

// noteApartSlow is noteApart of an object not known to have its values in
// its allocation, out of line so that noteApart is inlined.
//
//go:noinline
func noteApartSlow(o *Object, why apartWhy) {
	if o.valc != 0 {
		markApart[struct{}](o.shape, why)
	}
}

// markApart marks s as apart: some object of it may have its values in a
// table of its own.
//
//go:noinline
func markApart[_ any](s *shape, why apartWhy) {
	if s == nil || s.unique || s.loose || s.apart {
		return
	}
	news := !s.isApart()
	s.apart = true
	if s.side != nil && s.side.inside != nil {
		insideBroken[struct{}](s)
	}
	if news && s.tree != nil {
		s.tree.stats.Apart[why]++
	}
	if s.parent == nil && s.rootClass == ctorRootClass && s.proto != nil && s.proto.shape != nil && s.proto.shape.unique {
		// Its objects take the transitions of the root kept for its
		// prototype, if there is one yet (ctorChild).
		for i := 0; ; i++ {
			k := rootAt[struct{}](s.proto.shape, i)
			if k == nil {
				break
			}
			if k != s && k.rootClass == ctorRootClass && k.tree == s.tree {
				markApart[struct{}](k, why)
			}
		}
	}
}

// isApart reports whether some object of s, a shared layout, may have its
// values in a table of its own: whether s, or a layout it grew from, is
// marked.
func (s *shape) isApart() bool {
	for ; s != nil; s = s.parent {
		if s.apart {
			return true
		}
	}
	return false
}

// valuesInside reports whether every object of layout s has its values in
// its own allocation, objectRoom past its address, or has none: s is a
// shared layout of ordinary objects, and not apart. It is what s says now;
// what relies on it is told as it stops being so.
//
// A layout found apart by one it grew from is marked, which it is for good,
// so that the next ask ends at once: a compile asks it of each case of each
// property operation, 15,000 times in Octane's Gameboy, most of them of one
// object's layout of some two hundred properties.
func (s *shape) valuesInside() bool {
	if s == nil || s.unique || s.loose {
		return false
	}
	root := s
	for p := s; p != nil; p = p.parent {
		if p.apart {
			s.apart = true
			return false
		}
		root = p
	}
	return root.rootClass == ClassObject || root.rootClass == ctorRootClass || root.rootClass == emptyRootClass
}

// holdsValues reports whether o's values are in its allocation. The
// addresses are compared as numbers: one without room ends where they
// would be.
func (o *Object) holdsValues() bool {
	return uintptr(unsafe.Pointer(o.valp)) == uintptr(unsafe.Pointer(o))+objectRoom
}

// checkApart is an error where o's layout says its values are in its
// allocation and they are not.
func checkApart(o *Object) error {
	if !o.shape.valuesInside() || o.valc == 0 && o.valn == 0 || o.holdsValues() {
		return nil
	}
	return fmt.Errorf("an object of class %d, flags %#x, has %d values of room for %d in a table apart, and its layout of keys %v, from a root of class %d and room %d, is not marked",
		o.class, o.flags, o.valn, o.valc, o.shape.keys[:o.shape.n], o.shape.root().rootClass, o.shape.root().slack)
}

// ApartHeap is what a walk of a runtime's heap finds of where its ordinary
// objects' values are (apartHeap).
type ApartHeap struct {
	// Objects is the live ordinary objects with properties, Inside those
	// with the values in their allocation, and Promised those of a layout
	// that says so of every object it has (valuesInside).
	Objects, Inside, Promised int
	// Unmarked is the objects apart whose layout says they are not, which
	// is the engine's fault, and First the first of them.
	Unmarked int
	First    error
}

// ApartHeap walks the runtime's heap, as the memory meter does, for where its
// objects' values are, and checks each against its layout.
func (r *Runtime) ApartHeap() ApartHeap {
	var h ApartHeap
	m := r.meter
	if m == nil {
		// Marks of its own, past those a walk made before left (memoryMeter's
		// epoch).
		r.shapes.walks++
		m = &memoryMeter{seen: map[unsafe.Pointer]struct{}{}, epoch: r.shapes.walks}
	}
	m.visit = func(o *Object) {
		if err := checkApart(o); err != nil {
			if h.Unmarked++; h.First == nil {
				h.First = err
			}
		}
		if o.class != ClassObject || o.valn == 0 {
			return
		}
		h.Objects++
		if o.holdsValues() {
			h.Inside++
		}
		if o.shape.valuesInside() {
			h.Promised++
		}
	}
	m.walk(r)
	m.visit = nil
	return h
}
