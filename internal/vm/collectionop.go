package vm

// collectionOp is Map.prototype.get, has or set, or Set.prototype.has or
// add, op saying which, applied without a frame: on a Map or a Set, as each
// asks its receiver to be, a lookup or an addition calls nothing a script
// wrote and cannot throw, so no frame could show in a stack trace, as for
// Math's functions and push. It reports false for any other receiver, which
// the built-in is left to refuse, for an addition there is no room for, whose
// call then stops the script, and, from a pure body that may not store,
// for any addition. It is in the package's last files, after the hot ones.
//
// Math.random (elemRandom) is applied so too, whatever its receiver: the
// next number of the runtime's cache, which a call takes as a store, only
// where its body may store -- a body that missed after it would be run
// again, and draw again.
func (r *Runtime) collectionOp(op uint8, this Value, args []Value, mayStore bool) (Value, bool) {
	if op == elemRandom {
		if !mayStore {
			r.pureRefused = true
			return Undefined, false
		}
		if m := r.rnd; m != nil && m.count > 0 {
			// The cache's next, as random takes it: a host's source leaves
			// it empty (refillRandom takes one number at a time).
			m.count--
			return Float(m.numbers[m.count]), true
		}
		if r.hostRandom() {
			// A host's source, not trusted to run no script: the
			// built-in's call.
			return Undefined, false
		}
		return Float(r.random()), true
	}
	if op > elemRandom {
		return leafOps[op](r, this, args, mayStore)
	}
	if !this.IsObject() {
		return Undefined, false
	}
	cls := ClassSet
	switch op {
	case elemMapGet, elemMapHas, elemMapSet:
		cls = ClassMap
	}
	o := r.head(this.Object())
	if headClass(o) != cls || !o.HasExtern() {
		return Undefined, false
	}
	m, _ := r.refs.Payload(o).(*jsMap)
	if m == nil {
		return Undefined, false
	}
	switch op {
	case elemMapGet:
		v, _ := m.get(r, arg(args, 0))
		return v, true
	case elemMapHas, elemSetHas:
		_, ok := m.get(r, arg(args, 0))
		return Bool(ok), true
	}
	if !mayStore {
		r.pureRefused = true
		return Undefined, false
	}
	if op == elemMapSet {
		return this, m.set(r, arg(args, 0), arg(args, 1))
	}
	return this, m.addValue(arg(args, 0))
}
