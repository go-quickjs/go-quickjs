package vm

import (
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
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
// by reference: a pattern's own names are its code's constants, the same
// strings each time, and an entry keeps its strings alive, so that none of
// them can be another key's. A string's content is fixed but for one a loop
// is building (heap.StrFlagBuilding), of which no entry is made. Keys that
// meet no entry so -- another script's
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
// (shapeSide.rest): the n strings of the keys left out, as values, the
// rest's prototype, the layout it reaches, where the source has its values,
// in order -- block of them where they are its first, in order, the copy
// then one block, else 0 -- the keys' atoms, and the next entry, made before
// it. The layout's record traces what it refers to (shapeRecord).
type restLayout struct {
	_     [0]func()
	keys  [restKeys]Value
	atoms [restKeys]Atom
	next  *restLayout
	proto Object
	to    *shape
	slots []int32
	n     int32
	block int32
	// pool is the JIT's, objects of the layout that native code takes for
	// the rests it makes.
	pool unsafe.Pointer
}

// restByLayout is an object pattern's rest of o but the keys excluded by
// the layout kept for one (keepRest) of the same strings, or 0 where there
// is none.
//
//go:noinline
func restByLayout[_ any](r *Runtime, o Object, excluded []Value) Object {
	if e := restKept[struct{}](r, o, excluded); e != nil {
		return restOf[struct{}](r, e, o)
	}
	return 0
}

// restKept is the entry restByLayout makes a rest of, or nil.
func restKept[_ any](r *Runtime, o Object, excluded []Value) *restLayout {
	s := r.objShape(o)
	if s == nil || s.side == nil || r.objClass(o) != ClassObject || r.objFlags(o)&objHasExt != 0 {
		return nil
	}
next:
	for e := s.side.rest; e != nil; e = e.next {
		if int(e.n) != len(excluded) || e.proto != r.proto.object {
			continue
		}
		for i := range excluded {
			if excluded[i] != e.keys[i] {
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
func restByAtoms[_ any](r *Runtime, o Object, excluded []Value, skip []Atom) Object {
	s := r.objShape(o)
	for e := s.side.rest; e != nil; e = e.next {
		if int(e.n) != len(skip) || e.proto != r.proto.object || !slices.Equal(e.atoms[:e.n], skip) {
			continue
		}
		if keys, ok := r.restKeyStrings(excluded); ok {
			e.keys = keys
			r.heap.TouchRecord(heap.RecordShape, s.recordID)
		}
		return restOf[struct{}](r, e, o)
	}
	return 0
}

// restKeyStrings is the strings excluded as an entry keeps them, or false
// where a loop is still building one.
func (r *Runtime) restKeyStrings(excluded []Value) (keys [restKeys]Value, ok bool) {
	for i, k := range excluded {
		if r.heap.Header(heap.Ref(k.String())).Aux16&heap.StrFlagBuilding != 0 {
			return keys, false
		}
		keys[i] = k
	}
	return keys, true
}

// restOf is e's rest of o, or 0 where o's values are not its layout's.
func restOf[_ any](r *Runtime, e *restLayout, o Object) Object {
	if int(r.objValn(o)) != int(r.objShape(o).n) {
		return 0
	}
	out := newRest[struct{}](r, e)
	src := r.objVals(o)
	if e.block != 0 {
		for i, v := range src[:e.block] {
			r.storeProp(out, int32(i), v)
		}
	} else {
		for i, j := range e.slots {
			r.storeProp(out, int32(i), src[j])
		}
	}
	if verifyShapes {
		r.checkShape(out)
	}
	return out
}

// newRest is a rest object of e's layout, its values not yet given.
func newRest[_ any](r *Runtime, e *restLayout) Object {
	n := len(e.slots)
	out := r.newShapedLiteral(e.to, ClassObject, max(n, 1))
	r.heap.ObjSetValn(heap.Ref(out), uint32(n))
	if e.to.index == nil && n > linearScanLimit {
		r.objBuildIndex(out)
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
func keepRest[_ any](r *Runtime, o, out Object, c *forInKeys, excluded []Value, skip []Atom) {
	to, s := r.objShape(out), r.objShape(o)
	if to == nil || to.unique || to.loose || to.tree == nil || to.tree.building || int(r.objValn(out)) != int(to.n) ||
		int(r.objValn(o)) != int(s.n) || r.objFlags(o)&objHasExt != 0 {
		return
	}
	p := s.proto
	for p != 0 && p != r.proto.object {
		p = r.objProto(p)
	}
	if p == 0 {
		return
	}
	side := s.side
	kept := 0
	for e := side.rest; e != nil; e = e.next {
		kept++
	}
	if kept >= restsKept {
		return
	}
	keys, ok := r.restKeyStrings(excluded)
	if !ok {
		return
	}
	e := &restLayout{keys: keys, proto: p, n: int32(len(excluded))}
	copy(e.atoms[:], skip)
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
	r.heap.TouchRecord(heap.RecordShape, s.recordID)
}

// traceRests visits what the rests kept on the side of a layout refer to:
// its source layout keeps them.
func (d *shapeSide) traceRests(v *heap.Visitor) {
	for e := d.rest; e != nil; e = e.next {
		for i := range e.keys[:e.n] {
			v.VisitValue(e.keys[i].HeapValue())
			v.VisitAtom(uint32(e.atoms[i]))
		}
		v.VisitRef(heap.Ref(e.proto))
		v.VisitRecord(heap.RecordShape, e.to.recordID)
	}
}
