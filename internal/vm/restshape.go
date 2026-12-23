package vm

import (
	"slices"
	"unsafe"
)

// An object pattern's rest -- ({a, ...rest} = src) -- by the layout such a
// rest of such a source makes, as object spread is made by layout
// (spreadshape.go): what the rest object holds is fixed by the source's
// layout and the keys left out, so the layout it reaches, and where the
// source has its values, are found once (restShaped) and kept on the side
// of the source's layout (shapeSide.rest); the next rest of an object of
// that layout that leaves out the same keys is given both at once. Before,
// each rest looked its keys up in the atom table and took a transition for
// each value it copied. V8-like: V8's CloneObjectIC keeps so what a spread
// makes by the source's map, and V8 makes a rest in a builtin that copies
// key by key (CopyDataPropertiesWithExcludedProperties).
//
// The keys left out are told by the strings the pattern's registers hold,
// by address: a pattern's own names are its code's constants, the same
// strings each time. A string's content is fixed once anything else can see
// it (String's building), as the keys a string's atom is remembered by
// (keyAtoms) are told. Keys that meet no entry so -- another script's
// constants, a computed key made anew -- are told by their atoms, which
// restShaped has found by then, and the entry takes their strings for the
// next.
//
// An entry holds a rest's prototype, its realm's Object.prototype, and the
// layout from its root, and so is kept only where that prototype is on the
// source's own chain, as a spread's layouts are (spreadLayout): a source of
// one realm keeps no other alive.
//
// Its functions are generic, each instantiated with struct{} alone, for the
// reason spreadshape.go gives.

// restKeys is how many keys a rest kept by layout may leave out, and
// restsKept how many rests a source's layout keeps: the patterns that take
// objects of one layout apart, most often one or two. A layout that keeps
// as many keeps no more, as an inline cache takes no fifth layout: code
// that leaves out ever other keys (omit(o, key)) makes no entry each time.
const (
	restKeys  = 8
	restsKept = 4
)

// restLayout is what a source's layout keeps of a rest of its objects
// (shapeSide.rest): the n strings of the keys left out, the rest's
// prototype, the layout it reaches, where the source has its values, in
// order -- block of them where they are its first, in order, the copy then
// one block, else 0 -- the keys' atoms, and the next entry, made before it.
type restLayout struct {
	_     [0]func()
	keys  [restKeys]*String
	atoms [restKeys]Atom
	next  *restLayout
	proto *Object
	to    *shape
	slots []int32
	n     int32
	block int32
	// pool is the JIT's, objects of the layout that native code takes for
	// the rests it makes.
	pool unsafe.Pointer
}

// restByLayout is an object pattern's rest of o but the keys excluded by
// the layout kept for one (keepRest) of the same strings, or nil where there
// is none.
//
//go:noinline
func restByLayout[_ any](r *Runtime, o *Object, excluded []Value) *Object {
	if e := restKept[struct{}](r, o, excluded); e != nil {
		return restOf[struct{}](e, o)
	}
	return nil
}

// restKept is the entry restByLayout makes a rest of, or nil.
func restKept[_ any](r *Runtime, o *Object, excluded []Value) *restLayout {
	s := o.shape
	if s == nil || s.side == nil || o.class != ClassObject || o.flags&objHasExt != 0 {
		return nil
	}
next:
	for e := s.side.rest; e != nil; e = e.next {
		if int(e.n) != len(excluded) || e.proto != r.proto.object {
			continue
		}
		for i := range excluded {
			if !excluded[i].IsString() || excluded[i].String() != e.keys[i] {
				continue next
			}
		}
		return e
	}
	return nil
}

// restByAtoms is restByLayout with the keys excluded told by their atoms,
// skip, for o, which has a side and no record. The entry met takes the
// strings excluded, unless one is being built.
//
//go:noinline
func restByAtoms[_ any](r *Runtime, o *Object, excluded []Value, skip []Atom) *Object {
	for e := o.shape.side.rest; e != nil; e = e.next {
		if int(e.n) != len(skip) || e.proto != r.proto.object || !slices.Equal(e.atoms[:e.n], skip) {
			continue
		}
		var keys [restKeys]*String
		for i := range excluded {
			if keys[i] = excluded[i].String(); keys[i].building {
				return restOf[struct{}](e, o)
			}
		}
		e.keys = keys
		return restOf[struct{}](e, o)
	}
	return nil
}

// restOf is e's rest of o, or nil where o's values are not its layout's.
func restOf[_ any](e *restLayout, o *Object) *Object {
	if int(o.valn) != int(o.shape.n) {
		return nil
	}
	out := newRest[struct{}](e)
	dst := out.vals()
	if src := o.vals(); e.block != 0 {
		copy(dst, src[:e.block])
	} else {
		for i, j := range e.slots {
			dst[i] = src[j]
		}
	}
	if verifyShapes {
		checkShape(out)
	}
	return out
}

// newRest is a rest object of e's layout, its values not yet given.
func newRest[_ any](e *restLayout) *Object {
	n := len(e.slots)
	out := newShapedLiteral(e.to, ClassObject, max(n, 1))
	out.valn = uint32(n)
	if e.to.index == nil && n > linearScanLimit {
		out.buildIndex()
	}
	return out
}

// keepRest keeps, on o's layout's side, how restShaped made out of o but
// the strings excluded, whose atoms are skip: c is o's layout's keys. Only
// a rest whose layout is shared, reached from a shared root whose prototype
// is on o's chain, is kept, only of keys whose strings are done being built,
// and only where the layout keeps fewer than restsKept.
//
//go:noinline
func keepRest[_ any](r *Runtime, o, out *Object, c *forInKeys, excluded []Value, skip []Atom) {
	to := out.shape
	if to == nil || to.unique || to.loose || to.tree == nil || to.tree.building || int(out.valn) != int(to.n) ||
		int(o.valn) != int(o.shape.n) || o.flags&objHasExt != 0 {
		return
	}
	p := o.shape.proto
	for p != nil && p != r.proto.object {
		p = p.proto()
	}
	if p == nil {
		return
	}
	side := o.shape.side
	kept := 0
	for e := side.rest; e != nil; e = e.next {
		kept++
	}
	if kept >= restsKept {
		return
	}
	e := &restLayout{proto: p, n: int32(len(excluded))}
	copy(e.atoms[:], skip)
	for i := range excluded {
		if e.keys[i] = excluded[i].String(); e.keys[i].building {
			return
		}
	}
	block := true
next:
	for i, k := range c.atoms {
		for _, x := range skip {
			if x == k {
				continue next
			}
		}
		block = block && int(c.slots[i]) == len(e.slots)
		e.slots = append(e.slots, c.slots[i])
	}
	if block {
		e.block = int32(len(e.slots))
	}
	e.to = remember(to)
	e.next, side.rest = side.rest, e
}
