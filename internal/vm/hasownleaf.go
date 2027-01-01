package vm

// Object.prototype.hasOwnProperty as a native leaf (leafChecks): the
// interpreter and native code call it without a frame where nothing it does
// can run the script's code or throw, as V8 calls its builtin with no frame
// of JavaScript's. React asks it of each property an element is given,
// through a binding of its own -- for (k in props)
// hasOwnProperty.call(props, k) -- and of its reserved names,
// RESERVED.hasOwnProperty(k): ordinary calls of a built-in, each a frame and
// a tick in the interpreter, and from native code a call of Go with the
// frames of the levels it is called from (jitRegGoCallNested), some 17,000
// of them in each render of the SSR benchmark's page.
//
// The check passes where the receiver is an object, neither a proxy, whose
// getOwnPropertyDescriptor trap would run, nor a module namespace, whose
// bindings may be uninitialized, which throws; or a primitive but undefined
// and null, whose ToObject throws: its wrapper, which ToObject makes, runs
// nothing, as V8's builtin answers a number's or a string's without a
// frame -- a number's x.hasOwnProperty(k), whose method native code reads
// off Object.prototype, had left native code at each call. And the key is
// no object, which ToPropertyKey converts by calling its toString or
// valueOf.
//
// The built-in and its check are named functions, one after the other,
// which the layout lock holds (HO, internal/cmd/layoutpad): what a call
// runs, them and the native handlers and conversions around them, nearly
// fills some sets of Zen 2's op cache, and as a closure and a generic's
// method, which other closures and generics move, they had come to share
// one that was full, and the whole call was decoded anew each time. What
// sets the leaves up is generic, as regexpLeaves is, which calls
// objectLeaves as the realm's last setup of its leaves (regexpleaf.go).

// objectHasOwnProperty is Object.prototype.hasOwnProperty.
func objectHasOwnProperty(rt *Runtime, this Value, args []Value) (Value, error) {
	var name propertyName
	if err := rt.toPropertyName(arg(args, 0), &name); err != nil {
		return Undefined, err
	}
	o, err := rt.toObject(this)
	if err != nil {
		return Undefined, err
	}
	key, known := rt.keyFor(o, &name)
	if !known {
		return False, nil
	}
	has, err := rt.hasOwnPropOf(o, key)
	if err != nil {
		return Undefined, err
	}
	return Bool(has), nil
}

// leafHasOwnProperty is its leaf's check: whether hasOwnProperty, called
// on this with args, runs no script and cannot throw.
func leafHasOwnProperty(r *Runtime, this Value, args []Value) bool {
	if len(args) != 0 && args[0].IsObject() {
		return false
	}
	if !this.IsObject() {
		return !this.IsNullish()
	}
	cls := r.objClass(this.Object())
	return cls != ClassProxy && cls != ClassModuleNamespace
}

// objectLeaves gives the realm's Object.prototype.hasOwnProperty its
// leaf's op, Array.isArray its own (isArrayLeaf) and Object.create its own
// (createLeaf).
func objectLeaves[_ any](r *Runtime) {
	isArrayLeaf[struct{}](r)
	createLeaf[struct{}](r)
	m := r.objGetOwn(r.proto.object, r.atoms.intern("hasOwnProperty"))
	if !m.ok() || !m.value().IsObject() {
		return
	}
	if o := m.value().Object(); r.objFn(o) != nil && r.objFn(o).native != nil {
		setElemOp(r, o, elemObjHasOwn)
	}
}

// hasOwnLeafCheck gives the leaf its check.
func hasOwnLeafCheck[_ any]() {
	leafChecks[elemObjHasOwn] = leafHasOwnProperty
}
