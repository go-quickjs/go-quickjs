package vm

// The leaves of the weak collections' built-ins (reg_leaf.go).

// leafWeakMap is the receiver's WeakMap, or nil for another kind of receiver.
func leafWeakMap(r *Runtime, this Value) *weakMap {
	if !this.IsObject() {
		return nil
	}
	h := r.head(this.Object())
	if headClass(h) != ClassWeakMap || !h.HasExtern() {
		return nil
	}
	m, _ := r.refs.Payload(h).(*weakMap)
	return m
}

// leafWeakMapGet is WeakMap.prototype.get's leaf.
func leafWeakMapGet(r *Runtime, this Value, args []Value, _ bool) (Value, bool) {
	m := leafWeakMap(r, this)
	if m == nil {
		return Undefined, false
	}
	v, _ := m.get(r, arg(args, 0))
	return v, true
}

// leafWeakMapHas is WeakMap.prototype.has's leaf.
func leafWeakMapHas(r *Runtime, this Value, args []Value, _ bool) (Value, bool) {
	m := leafWeakMap(r, this)
	if m == nil {
		return Undefined, false
	}
	_, ok := m.get(r, arg(args, 0))
	return Bool(ok), true
}

// leafWeakMapDelete is WeakMap.prototype.delete's leaf.
func leafWeakMapDelete(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
	m := leafWeakMap(r, this)
	if m == nil {
		return Undefined, false
	}
	if !mayStore {
		r.pureRefused = true
		return Undefined, false
	}
	return Bool(m.delete(r, arg(args, 0))), true
}

// leafWeakSet is the receiver's WeakSet, or nil for another kind of receiver.
func leafWeakSet(r *Runtime, this Value) *weakSet {
	if !this.IsObject() {
		return nil
	}
	h := r.head(this.Object())
	if headClass(h) != ClassWeakSet || !h.HasExtern() {
		return nil
	}
	s, _ := r.refs.Payload(h).(*weakSet)
	return s
}

// leafWeakSetHas is WeakSet.prototype.has's leaf.
func leafWeakSetHas(r *Runtime, this Value, args []Value, _ bool) (Value, bool) {
	s := leafWeakSet(r, this)
	if s == nil {
		return Undefined, false
	}
	return Bool(s.has(r, arg(args, 0))), true
}

// leafWeakSetAdd is WeakSet.prototype.add's leaf.
func leafWeakSetAdd(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
	s := leafWeakSet(r, this)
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
	return this, s.add(r, v)
}

// leafWeakSetDelete is WeakSet.prototype.delete's leaf.
func leafWeakSetDelete(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
	s := leafWeakSet(r, this)
	if s == nil {
		return Undefined, false
	}
	if !mayStore {
		r.pureRefused = true
		return Undefined, false
	}
	return Bool(s.delete(r, arg(args, 0))), true
}

// leafWeakMapSet is WeakMap.prototype.set's leaf.
func leafWeakMapSet(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
	m := leafWeakMap(r, this)
	if m == nil {
		return Undefined, false
	}
	if !mayStore {
		r.pureRefused = true
		return Undefined, false
	}
	k := arg(args, 0)
	if !k.IsObject() && !r.canBeWeak(k) {
		return Undefined, false
	}
	return this, m.set(r, k, arg(args, 1))
}
