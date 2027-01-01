package vm

// A module namespace object.
//
// `import * as ns from "m"` gives an object whose properties are the module's
// exports, and it is deliberately rigid: it has no prototype, it is not
// extensible, nothing can be added to it or removed from it, and its properties
// cannot be written. What a module exports is fixed when it is compiled, so an
// object that let any of that change would be lying.
//
// The exports themselves are live: reading one reads the binding now, which is
// what makes a cycle between two modules work. So the storage is an accessor
// while the object reports a data property, which is the one place the two have
// to disagree.
//
// It is a separate object from the module's environment, which doubles as the
// scope its code resolves names against and therefore has to have the global
// object as its prototype -- the opposite of what a namespace needs.

// namespaceObject returns the module's namespace, building it on first use.
func (r *Runtime) namespaceObject(m *Module) (Object, error) {
	if m.ns != 0 {
		return m.ns, nil
	}
	return r.buildNamespace(m, false)
}

// buildNamespace builds a module's namespace, or with deferred its deferred
// namespace: the same exports, which using runs the module first.
func (r *Runtime) buildNamespace(m *Module, deferred bool) (Object, error) {
	// The object is recorded before it is filled in, because a module may
	// export its own namespace -- directly or round a cycle -- and building it
	// twice would never finish.
	ns := r.newObj(0, ClassModuleNamespace)
	r.objSetData(ns, m)
	tag := "Module"
	if deferred {
		r.objSetData(ns, &deferredModule{m})
		tag = "Deferred Module"
		m.deferredNS = ns
	} else {
		m.ns = ns
	}
	r.touchModule(m)
	fail := func(err error) (Object, error) {
		if deferred {
			m.deferredNS = 0
		} else {
			m.ns = 0
		}
		return 0, err
	}

	// The names are resolved through the whole graph, since a star re-export
	// contributes what another module exports, and one the graph cannot decide
	// is left out rather than reported.
	names, err := r.namespaceNames(m)
	if err != nil {
		return fail(err)
	}
	for _, exported := range names {
		b, err := r.resolveExport(m, exported, nil)
		if err != nil {
			return fail(err)
		}
		if b == nil || b.ambiguous {
			continue
		}
		// A deferred namespace answers "then" the way it answers a symbol:
		// as an ordinary object with nothing there, so that promise
		// machinery looking for a then method neither runs the module nor
		// finds one.
		if deferred && exported == "then" {
			continue
		}
		src := b.module
		if b.local == nsBindingName || b.local == deferredNSBindingName {
			// The export is another module's namespace rather than one of its
			// bindings, so there is nothing to read through.
			namespace := r.namespaceObject
			if b.local == deferredNSBindingName {
				namespace = r.deferredNamespaceObject
			}
			inner, err := namespace(src)
			if err != nil {
				return fail(err)
			}
			r.defineAccessor(ns, r.atoms.intern(exported),
				r.newNativeFuncWith("get "+exported, 0, nsInnerGetterFn, Obj(inner)),
				0, propEnumerable|propNamespaceExport)
			continue
		}
		key := r.atoms.intern(b.local)
		bindObj := r.newObjExt(0, ClassObject, 0)
		r.objSetData(bindObj, &nsBindingGetterData{src: src, key: key, exported: exported})
		getter := r.newNativeFuncWith("get "+exported, 0, nsBindingGetterFn, Obj(bindObj))
		// Writable and enumerable, as the specification says, but not
		// configurable: what a module exports cannot change.
		r.defineAccessor(ns, r.atoms.intern(exported), getter, 0,
			propEnumerable|propNamespaceExport)
	}

	// The tag is the one property that is not an export. It is an ordinary
	// data property rather than a live binding, fixed in every respect.
	r.objSetOwnRaw(ns, r.atoms.internSymbol(r.wellKnown.toStringTag), Str(r.newString(tag)), 0)

	r.objClearFlags(ns, objExtensible)
	return ns, nil
}

type nsBindingGetterData struct {
	src      *Module
	key      Atom
	exported string
}

func nsInnerGetterFn(rt *Runtime, _ Value, _ []Value) (Value, error) {
	return rt.objFn(rt.currentCallee()).capture(0), nil
}

func nsBindingGetterFn(rt *Runtime, _ Value, _ []Value) (Value, error) {
	d := rt.objData(rt.objFn(rt.currentCallee()).capture(0).Object()).(*nsBindingGetterData)
	return rt.readModuleBinding(d.src, d.key, d.exported)
}

// namespaceDefine applies a define to a module namespace's export.
//
// The only define it accepts is one that describes the property already there:
// a namespace's exports are fixed, so a program can check their shape but not
// change it.
func (r *Runtime) namespaceDefine(o Object, key Atom, d *propDesc) (bool, error) {
	cur, err := r.namespaceDescriptor(o, key)
	if err != nil {
		return false, err
	}
	switch {
	case cur == nil:
		return false, nil
	case d.hasGet || d.hasSet:
		return false, nil
	case d.hasConfigurable && d.configurable:
		return false, nil
	case d.hasEnumerable && !d.enumerable:
		return false, nil
	case d.hasWritable && !d.writable:
		return false, nil
	case d.hasValue:
		return r.SameValue(d.value, cur.value), nil
	}
	return true, nil
}

// namespaceDescriptor reports an export as the data property it is, rather than
// as the accessor it is stored as. It reports nil for anything that is not an
// export, which the caller then describes in the ordinary way.
func (r *Runtime) namespaceDescriptor(o Object, key Atom) (*propDesc, error) {
	p := r.objGetOwnVisible(o, key)
	if !p.ok() || p.flags()&propNamespaceExport == 0 {
		return nil, nil
	}
	v := Undefined
	if a := p.getterSetter(); a != 0 {
		if getter := r.accessorGetter(a); getter != 0 {
			// Describing an export reads it, because the value is part of the
			// description -- so a binding still in its dead zone makes even
			// getOwnPropertyDescriptor throw.
			got, err := r.call(Obj(getter), Obj(o), nil)
			if err != nil {
				return nil, err
			}
			v = got
		}
	}
	return &propDesc{
		value: v, hasValue: true,
		writable: true, hasWritable: true,
		enumerable: true, hasEnumerable: true,
		configurable: false, hasConfigurable: true,
	}, nil
}
