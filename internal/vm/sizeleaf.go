package vm

// The getters of Map.prototype.size and Set.prototype.size as leaves
// (reg_leaf.go): on a Map, or a Set, each reads its count, which runs nothing
// and cannot throw. A read of the property is a call of its getter, which
// native code makes as the leaf's call (ssa.AccessorSite's Leaf). Of any other
// receiver, the getter's own call throws.

// sizeLeaves gives the getters of size of p, Map.prototype or Set.prototype,
// their leaf's op.
func sizeLeaves(r *Runtime, p Object, op uint8) {
	if getter, _, ok := r.accessorOf(r.objGetOwn(p, r.atoms.intern("size")).value()); ok && getter != 0 {
		setElemOp(r, getter, op)
	}
}

// leafSize is the count of the Map or the Set this is, class saying which.
func leafSize(r *Runtime, this Value, class Class) (Value, bool) {
	if !this.IsObject() {
		return Undefined, false
	}
	h := r.head(this.Object())
	if headClass(h) != class || !h.HasExtern() {
		return Undefined, false
	}
	m, _ := r.refs.Payload(h).(*jsMap)
	if m == nil {
		return Undefined, false
	}
	return Int(m.size), true
}

// leafMapSize is Map.prototype.size's getter's leaf.
func leafMapSize(r *Runtime, this Value, _ []Value, _ bool) (Value, bool) {
	return leafSize(r, this, ClassMap)
}

// leafSetSize is Set.prototype.size's getter's leaf.
func leafSetSize(r *Runtime, this Value, _ []Value, _ bool) (Value, bool) {
	return leafSize(r, this, ClassSet)
}
