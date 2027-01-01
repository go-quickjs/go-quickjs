package vm

// A write site's cache that remembers a setter, as a read's remembers a
// getter: setPropCached calls these, which are kept out of the hot files
// (see the package comment) since only a write that reaches a setter needs
// them.

// setterNext is a write cache entry's next for a setter's entry: no shape,
// so that a check for a plain write, that next is nil, refuses it, and
// nothing mistakes it for an addition's.
var setterNext = &shape{}

// cachedSetter is a write of key to o by a setter its cache found, if the
// accessor is where it was: its setter, as it now is, is called with o as
// this. It reports false for one with no setter, or not found, which the
// long way is left to answer.
func (r *Runtime) cachedSetter(c *propCache, o Object, key Atom, v Value) (bool, error) {
	h := r.cacheHolder(c, o)
	if h == 0 {
		return false, nil
	}
	if verifyShapes {
		r.checkShape(o)
		r.checkShape(h)
		if p := r.objShape(h).keys[c.idx]; p.key != key || p.flags&propAccessor == 0 {
			panic("write cache's accessor is not where it was for " + r.atoms.name(key))
		}
	}
	a := r.objVals(h)[c.idx].accessorPair()
	if a == 0 {
		return false, nil
	}
	setter := r.accessorSetter(a)
	if setter == 0 {
		return false, nil
	}
	return true, r.callSetter(setter, o, v)
}

// fillSetterCache remembers, after a write of key to o that left its layout
// before as it was, the setter the write may have called: the read cache's
// walk finds one as it finds a getter. It reports whether it did; anything
// else the walk finds is not kept.
func (r *Runtime) fillSetterCache(c *propCache, o Object, key Atom, before *shape) bool {
	// What the read's fill learns is counted from the entry as the write
	// leaves it (jitCountHeld): a setter's, or what the site had.
	saved, learns, feed := *c, r.jitLearnsNow(), jitBuilt && r.jitOn()
	var held jitHeld
	if feed {
		jitHeldOf(c, &held)
	}
	r.fillPropCache(c, o, key, true)
	r.jitLearnsBack(learns)
	ok := c.getter && c.shape == before
	if ok {
		c.next = setterNext
	} else {
		*c = saved
	}
	if feed {
		r.jitCountHeld(c, &held)
	}
	return ok
}

// callSetter calls a setter with o as this and v, from the runtime's
// argument stack rather than a list made for the call.
func (r *Runtime) callSetter(setter, o Object, v Value) error {
	i := len(r.argStack)
	r.argStack = append(r.argStack, v)
	_, err := r.callDirect(Obj(setter), Obj(o), r.argStack[i:i+1:i+1])
	r.argStack[i] = Undefined
	r.argStack = r.argStack[:i]
	return err
}
