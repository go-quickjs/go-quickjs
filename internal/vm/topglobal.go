package vm

// getGlobalAt is get_global's slow path, of the name with index at in
// cl's names and the cache site, in frame f of closure cl, whose pc is the
// read's.
func (r *Runtime) getGlobalAt(f *frame, cl *closure, at, siteAt uint32) (Value, error) {
	const kind = propAccessor | propPrivate | propDeleted | propUninit
	name := cl.names[at]
	env := cl.scope()
	if f.evalVars != 0 {
		if p := r.evalVarProp(f.evalVars, name); p.ok() {
			return p.value(), nil
		}
	}
	if r.lexShadows(name) {
		if p := r.globalLexProp(env, name); p.ok() {
			if p.value().IsUninitialized() {
				return Undefined, r.throwReferenceError(
					"cannot access %q before it is initialized", r.atoms.name(name))
			}
			return p.value(), nil
		}
	}
	site := &cl.ic[siteAt]
	h := r.head(env)
	s, n := r.headShape(h), r.refs.PropsLen(h)
	if i := uint(site.idx); i < uint(n) {
		if p := s.keys[i]; p.key == name && p.flags&kind == 0 {
			if site.p1 != env {
				r.cacheGlobal(site, env)
			}
			return r.headVal(h, int32(i)), nil
		}
	}
	if i := s.find(int(n), name); i >= 0 && s.keys[i].flags&kind == 0 {
		r.noteGlobalSlot(site, env, i)
		return r.headVal(h, i), nil
	}
	if !r.isGlobalScope(env) {
		if p := r.moduleLexProp(env, name); p.ok() {
			if p.flags()&propUninit != 0 {
				return Undefined, r.throwReferenceError(
					"cannot access %q before it is initialized", r.atoms.name(name))
			}
			if p.flags()&(propAccessor|propPrivate|propDeleted) == 0 {
				return p.value(), nil
			}
		}
	}
	if r.chainHasProxy(env) {
		has, err := r.hasPropErr(env, name)
		if err != nil {
			return Undefined, err
		}
		if !has {
			return Undefined, r.throwReferenceError("%s is not defined", r.atoms.name(name))
		}
	}
	v, err := r.siteProp(env, name, r.globalReceiver(env))
	if err != nil {
		return Undefined, err
	}
	if v.IsUndefined() {
		env = cl.scope() // asked again: nothing is held over a getter that may wait
		if !r.chainHasProxy(env) && !r.hasProp(env, name) {
			return Undefined, r.throwReferenceError("%s is not defined", r.atoms.name(name))
		}
	}
	return v, nil
}

// setGlobalIn stores v to the global set_global or set_global_strict
// names, of the name with index at in cl's names and the cache site, in
// frame f of closure cl, as strict code does where strict says so.
func (r *Runtime) setGlobalIn(f *frame, cl *closure, at, siteAt uint32, v Value, strict bool) error {
	name := cl.names[at]
	env := cl.scope()
	if f.evalVars != 0 {
		if p := r.evalVarProp(f.evalVars, name); p.ok() {
			p.setValue(v)
			return nil
		}
	}
	lex := ownProp{i: -1}
	if r.objValn(r.globalLex) != 0 {
		lex = r.globalLexProp(env, name)
	}
	if p := lex; p.ok() {
		switch {
		case p.value().IsUninitialized():
			return r.throwReferenceError(
				"cannot access %q before it is initialized", r.atoms.name(name))
		case p.flags()&propWritable == 0:
			return r.throwTypeError("assignment to constant variable %q", r.atoms.name(name))
		}
		r.objWritten(p.o, p.i, v)
		p.setValue(v)
		return nil
	}
	if !r.isGlobalScope(env) {
		if p := r.moduleLexProp(env, name); p.ok() {
			switch {
			case p.flags()&propUninit != 0:
				return r.throwReferenceError(
					"cannot access %q before it is initialized", r.atoms.name(name))
			case p.flags()&(propWritable|propAccessor) == 0:
				return r.throwTypeError("assignment to constant variable %q", r.atoms.name(name))
			}
			if p.flags()&(propAccessor|propPrivate|propDeleted) == 0 {
				p.setValue(v)
				return nil
			}
		}
	}
	if i := r.globalSlot(env, &cl.ic[siteAt], name); i >= 0 {
		if s := &cl.ic[siteAt]; s.p1 != env {
			r.cacheGlobal(s, env)
		}
		if p := r.objShape(env).keys[i]; p.flags&(propAccessor|propPrivate|propDeleted|propUninit) == 0 &&
			p.flags&propWritable != 0 {
			r.objWritten(env, i, v)
			r.storeProp(env, i, v)
			return nil
		}
	}
	if strict && !(r.nodeQuirks && r.chainHasProxy(env)) {
		has, err := r.hasPropErr(env, name)
		if err != nil {
			return err
		}
		if !has {
			return r.throwReferenceError("%s is not defined", r.atoms.name(name))
		}
	}
	_, err := r.setProp(env, name, v, r.globalReceiver(env), strict)
	return err
}

// globalRefResolves is strict mode's question before an assignment to the
// global name: whether it resolves to anything, which an assignment to a
// name that does not is an error. Each case is a way to find the name; the
// global object's own table, which is where a global variable is, is asked
// first. site is the check's cache site.
func (r *Runtime) globalRefResolves(f *frame, cl *closure, site uint32, name Atom) (bool, error) {
	env := cl.scope()
	switch {
	case r.hasOwnGlobal(env, &cl.ic[site], name):
	case f.evalVars != 0 && r.evalVarProp(f.evalVars, name).ok():
	case r.globalLexProp(env, name).ok():
	case !r.isGlobalScope(env) && r.moduleLexProp(env, name).ok():
	case r.nodeQuirks && r.chainHasProxy(env):
		// V8 asks a proxy on the global object's chain nothing before the
		// store, which it counts as finding the name.
	default:
		return r.hasPropErr(env, name)
	}
	return true, nil
}

// setGlobalStrict is set_global_strict: check_global_ref, assert_resolved
// and set_global for a value that ran no code, so asked one straight after
// the other.
func (r *Runtime) setGlobalStrict(f *frame, cl *closure, at, siteAt uint32, v Value, strict bool) error {
	name := cl.names[at]
	found, err := r.globalRefResolves(f, cl, siteAt, name)
	if err != nil {
		return err
	}
	if !found {
		return r.throwReferenceError("%s is not defined", r.atoms.name(name))
	}
	return r.setGlobalIn(f, cl, at, siteAt, v, strict)
}
