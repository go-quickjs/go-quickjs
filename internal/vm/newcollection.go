package vm

// An empty Map, Set, WeakMap or WeakSet, which is what `new Map()` makes: with
// nothing to fill it from, its constructor runs no script and throws nothing.
// The prototype is the constructor's own, whose property no script can change,
// where the constructor is new.target itself.

// collectionKind is a collection's place among the realm's collectionCtors.
type collectionKind uint8

const (
	collectionMap collectionKind = iota
	collectionSet
	collectionWeakMap
	collectionWeakSet
	collectionKinds
)

// noteCollection has the realm know ctor, of prototype p, as kind's constructor.
func (r *Runtime) noteCollection(kind collectionKind, ctor, p Object) {
	r.collectionCtors[kind], r.collectionProtos[kind] = ctor, p
}

// newCollection is what ctor constructs of no argument, itself new.target, or 0
// where ctor is not one of this realm's collections'.
func (r *Runtime) newCollection(ctor Object) Object {
	for k, c := range r.collectionCtors {
		if c == ctor {
			return r.emptyCollection(collectionKind(k), r.collectionProtos[k])
		}
	}
	return 0
}

// emptyCollection is an empty collection of kind, of prototype p.
func (r *Runtime) emptyCollection(kind collectionKind, p Object) Object {
	switch kind {
	case collectionMap:
		o := r.newObj(p, ClassMap)
		r.objSetData(o, newJSMap(r))
		return o
	case collectionSet:
		o := r.newObj(p, ClassSet)
		r.objSetData(o, newJSMap(r))
		return o
	case collectionWeakMap:
		o := r.newObj(p, ClassWeakMap)
		r.objSetData(o, newWeakMap(o))
		return o
	}
	o := r.newObj(p, ClassWeakSet)
	r.objSetData(o, newWeakSet(o))
	return o
}
