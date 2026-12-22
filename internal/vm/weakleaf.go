package vm

// The leaves of the weak collections' built-ins (reg_leaf.go). They are in
// one stretch with the collections' own code (weakmap.go, weakset.go),
// which the layout lock holds by its position WM, and what a WeakMap's set
// runs of it comes first and together, leafWeakMapSet to (*weakMap).setRefs:
// less than the 4 KB in which no two of its lines share a set of the op
// cache, and moved by no change elsewhere.

// leafWeakMap is the receiver's WeakMap, or nil for another kind of
// receiver.
func leafWeakMap(this Value) *weakMap {
	if !this.IsObject() {
		return nil
	}
	o := this.Object()
	if m, ok := o.dataOf().(*weakMap); ok && o.class == ClassWeakMap {
		return m
	}
	return nil
}

// leafWeakMapGet is WeakMap.prototype.get's leaf.
func leafWeakMapGet(r *Runtime, this Value, args []Value, _ bool) (Value, bool) {
	m := leafWeakMap(this)
	if m == nil {
		return Undefined, false
	}
	v, _ := m.get(r, arg(args, 0))
	return v, true
}

// leafWeakMapHas is WeakMap.prototype.has's leaf.
func leafWeakMapHas(r *Runtime, this Value, args []Value, _ bool) (Value, bool) {
	m := leafWeakMap(this)
	if m == nil {
		return Undefined, false
	}
	_, ok := m.get(r, arg(args, 0))
	return Bool(ok), true
}

// leafWeakMapDelete is WeakMap.prototype.delete's leaf.
func leafWeakMapDelete(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
	m := leafWeakMap(this)
	if m == nil {
		return Undefined, false
	}
	if !mayStore {
		r.pureRefused = true
		return Undefined, false
	}
	return Bool(m.delete(arg(args, 0))), true
}

// leafWeakSet is the receiver's WeakSet, or nil for another kind of
// receiver.
func leafWeakSet(this Value) *weakSet {
	if !this.IsObject() {
		return nil
	}
	o := this.Object()
	if s, ok := o.dataOf().(*weakSet); ok && o.class == ClassWeakSet {
		return s
	}
	return nil
}

// leafWeakSetHas is WeakSet.prototype.has's leaf.
func leafWeakSetHas(_ *Runtime, this Value, args []Value, _ bool) (Value, bool) {
	s := leafWeakSet(this)
	if s == nil {
		return Undefined, false
	}
	return Bool(s.has(arg(args, 0))), true
}

// leafWeakSetAdd is WeakSet.prototype.add's leaf.
func leafWeakSetAdd(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
	s := leafWeakSet(this)
	if s == nil {
		return Undefined, false
	}
	if !mayStore {
		r.pureRefused = true
		return Undefined, false
	}
	v := arg(args, 0)
	if !r.canBeWeak(v) {
		return Undefined, false
	}
	s.add(v)
	return this, true
}

// leafWeakSetDelete is WeakSet.prototype.delete's leaf.
func leafWeakSetDelete(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
	s := leafWeakSet(this)
	if s == nil {
		return Undefined, false
	}
	if !mayStore {
		r.pureRefused = true
		return Undefined, false
	}
	return Bool(s.delete(arg(args, 0))), true
}

// leafWeakMapSet is WeakMap.prototype.set's leaf. It comes last, what it
// calls following it in weakmap.go.
func leafWeakMapSet(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
	m := leafWeakMap(this)
	if m == nil {
		return Undefined, false
	}
	if !mayStore {
		r.pureRefused = true
		return Undefined, false
	}
	k := arg(args, 0)
	if !r.canBeWeak(k) {
		return Undefined, false
	}
	refs := weakRefsOf(k, false, nil)
	if refs == nil && k.IsObject() &&
		(jitBreaksCode(k.Object()) || jitAddApart(k.Object(), shapeEdge{atomWeakMapRefs, propPrivate})) {
		// A key's first entry adds to its layout (newWeakMapRefs),
		// which may break code that depends on it, the code calling
		// among them: the call with a frame makes it (jitBreaksCode).
		return Undefined, false
	}
	m.setRefs(r, k, arg(args, 1), refs)
	return this, true
}
