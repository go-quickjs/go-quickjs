package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// Defining a property.
//
// Object.defineProperty is where an object's shape is actually decided, and it
// is not a plain assignment: a property that was declared non-configurable
// cannot be redefined, a non-extensible object cannot gain one, and an array's
// length has rules of its own. Those checks are what a script relies on when it
// freezes an object and hands it out, so getting them wrong quietly undoes
// every use of Object.freeze.

// propDesc is a property descriptor as written, with a flag per field saying
// whether it was present at all.
//
// The distinction matters: {writable: false} makes a property non-writable,
// while {} leaves whatever was there alone.
type propDesc struct {
	value  Value
	getter Object
	setter Object

	writable     bool
	enumerable   bool
	configurable bool

	hasValue        bool
	hasGet          bool
	hasSet          bool
	hasWritable     bool
	hasEnumerable   bool
	hasConfigurable bool
}

func (d *propDesc) isAccessor() bool { return d.hasGet || d.hasSet }
func (d *propDesc) isData() bool     { return d.hasValue || d.hasWritable }

// generic reports a descriptor that says nothing about the kind of property,
// only about its attributes.
func (d *propDesc) generic() bool { return !d.isAccessor() && !d.isData() }

// toDescriptor reads a descriptor object into its parsed form.
func (r *Runtime) toDescriptor(desc Value) (*propDesc, error) {
	if !desc.IsObject() {
		return nil, r.throwTypeError("a property descriptor must be an object")
	}
	o := desc.Object()
	d := &propDesc{value: Undefined}
	// A getter of the descriptor may be the only one to have what the one
	// before it gave.
	sc := r.openHeld()
	defer r.closeHeld(sc)
	r.hold(d)

	read := func(name Atom) (Value, bool, error) {
		has, err := r.hasPropErr(o, name)
		if err != nil || !has {
			return Undefined, false, err
		}
		v, err := r.getProp(o, name, desc)
		return v, true, err
	}

	v, ok, err := read(atomEnumerable)
	if err != nil {
		return nil, err
	}
	d.enumerable, d.hasEnumerable = r.Truthy(v), ok

	v, ok, err = read(atomConfigurable)
	if err != nil {
		return nil, err
	}
	d.configurable, d.hasConfigurable = r.Truthy(v), ok

	v, ok, err = read(atomValue)
	if err != nil {
		return nil, err
	}
	d.value, d.hasValue = v, ok

	v, ok, err = read(atomWritable)
	if err != nil {
		return nil, err
	}
	d.writable, d.hasWritable = r.Truthy(v), ok

	v, ok, err = read(atomGet)
	if err != nil {
		return nil, err
	}
	if ok {
		if !r.isCallable(v) && !v.IsUndefined() {
			return nil, r.throwTypeError("a getter must be a function")
		}
		d.hasGet = true
		if v.IsObject() {
			d.getter = v.Object()
		}
	}

	v, ok, err = read(atomSet)
	if err != nil {
		return nil, err
	}
	if ok {
		if !r.isCallable(v) && !v.IsUndefined() {
			return nil, r.throwTypeError("a setter must be a function")
		}
		d.hasSet = true
		if v.IsObject() {
			d.setter = v.Object()
		}
	}

	if d.isAccessor() && d.isData() {
		return nil, r.throwTypeError(
			"a property descriptor cannot be both an accessor and a data descriptor")
	}
	return d, nil
}

// definePropertyFromDescriptor implements Object.defineProperty.
func (r *Runtime) definePropertyFromDescriptor(target Object, key Atom, desc Value) error {
	d, err := r.toDescriptor(desc)
	if err != nil {
		return err
	}
	ok, err := r.defineHeld(target, key, d)
	if err != nil {
		return err
	}
	if !ok {
		return r.throwTypeError("cannot redefine property %q", r.atoms.name(key))
	}
	return nil
}

// defineHeld is defineProperty of a descriptor read from a script's object,
// whose values nothing else need have.
func (r *Runtime) defineHeld(o Object, key Atom, d *propDesc) (bool, error) {
	sc := r.openHeld()
	r.hold(d)
	ok, err := r.defineProperty(o, key, d)
	r.closeHeld(sc)
	return ok, err
}

func (d *propDesc) traceHeld(v *heap.Visitor) {
	if d == nil {
		return
	}
	v.VisitValue(d.value.HeapValue())
	visitObjRef(v, d.getter)
	visitObjRef(v, d.setter)
}

// defineProperty applies a descriptor, reporting whether it was allowed.
//
// The caller decides what a refusal means: Object.defineProperty throws,
// Reflect.defineProperty returns false.
func (r *Runtime) defineProperty(o Object, key Atom, d *propDesc) (bool, error) {
	if o == r.global {
		if entry := r.lazyGlobals[key]; entry != nil {
			entry.settleNow(r)
		}
	}
	// A proxy decides for itself what defining a property means.
	if p := r.proxyOf(o); p != nil {
		return r.proxyDefineProperty(p, key, r.descriptorObject(d))
	}
	// A module namespace's exports are fixed. Its symbol-keyed properties are
	// ordinary, which is why only the string keys are diverted.
	if r.objClass(o) == ClassModuleNamespace {
		if err := r.touchDeferred(o, key); err != nil {
			return false, err
		}
	}
	if r.objClass(o) == ClassModuleNamespace && !r.atoms.IsSymbol(key) {
		return r.namespaceDefine(o, key, d)
	}
	if key == atomLength && r.objClass(o) == ClassArray {
		return r.defineArrayLength(o, d)
	}
	// A numeric key on a typed array names a slot in its buffer, not a
	// property, and the attributes of those are fixed.
	if r.objClass(o) == ClassTypedArray {
		if ix := r.typedArrayIndex(o, key); ix.numeric {
			return r.typedArrayDefine(o, ix, d)
		}
	}
	// An array whose length cannot change cannot grow, so an index at or past
	// the end is refused before anything is defined. An index below the end is
	// a property like any other.
	if r.objClass(o) == ClassArray && r.objFlags(o)&objArrayLengthWritable == 0 {
		if ix, ok := r.atoms.arrayIndex(key); ok && ix >= r.objArrayLen(o) {
			return false, nil
		}
	}
	// A function's name and length are synthesized, so they have to exist
	// before a redefinition can be checked against them.
	r.materializeFunctionProp(o, key)

	existing, err := r.currentDescriptor(o, key)
	if err != nil {
		return false, err
	}
	if existing == nil {
		// A new property needs room for it.
		if !r.objIsExtensible(o) {
			return false, nil
		}
		if err := r.installProperty(o, key, d, nil); err != nil {
			return false, err
		}
		if r.objClass(o) == ClassArray {
			if ix, ok := r.atoms.arrayIndex(key); ok {
				r.growArrayLength(o, ix)
			}
		}
		return true, nil
	}

	if !r.validateRedefine(existing, d) {
		return false, nil
	}
	if err := r.installProperty(o, key, d, existing); err != nil {
		return false, err
	}
	return true, nil
}

// validateRedefine reports whether an existing property may be redefined.
//
// A configurable property may become anything. A non-configurable one is
// frozen in almost every respect: the single exception is that a writable data
// property may have its value changed and its writability turned off, which is
// what makes a one-way transition to read-only possible.
func (r *Runtime) validateRedefine(cur *propDesc, d *propDesc) bool {
	if d.generic() && !d.hasEnumerable && !d.hasConfigurable {
		// An empty descriptor asks for nothing and is always allowed.
		return true
	}
	if cur.configurable {
		return true
	}

	if d.hasConfigurable && d.configurable {
		return false
	}
	if d.hasEnumerable && d.enumerable != cur.enumerable {
		return false
	}
	if d.generic() {
		return true
	}
	// The kind of property cannot change.
	if cur.isAccessor() != d.isAccessor() {
		return false
	}
	if cur.isAccessor() {
		if d.hasGet && d.getter != cur.getter {
			return false
		}
		if d.hasSet && d.setter != cur.setter {
			return false
		}
		return true
	}
	if !cur.writable {
		if d.hasWritable && d.writable {
			return false
		}
		if d.hasValue && !r.SameValue(d.value, cur.value) {
			return false
		}
	}
	return true
}

// currentDescriptor reads an own property into descriptor form, or nil if there
// is none.
func (r *Runtime) currentDescriptor(o Object, key Atom) (*propDesc, error) {
	if o == r.global {
		// A global built when first read is the data property it stands
		// for to anything that looks at its attributes.
		if entry := r.lazyGlobals[key]; entry != nil {
			entry.settleNow(r)
		}
	}
	if r.objClass(o) == ClassModuleNamespace {
		if err := r.touchDeferred(o, key); err != nil {
			return nil, err
		}
		// An export is stored as an accessor, because it is live, but it is a
		// data property: what a module exports is a value, not a way of
		// computing one. Anything else there is described in the ordinary way.
		d, err := r.namespaceDescriptor(o, key)
		if err != nil || d != nil {
			return d, err
		}
	}
	if r.objClass(o) == ClassTypedArray {
		ix := r.typedArrayIndex(o, key)
		if ix.numeric {
			if !ix.valid {
				return nil, nil
			}
			// An element of an immutable buffer is as fixed as a frozen
			// property: it cannot be written or reconfigured.
			t := r.objData(o).(*typedArrayData)
			mutable := !t.storage().immutable
			return &propDesc{
				value: t.getElem(ix.i), hasValue: true,
				writable: mutable, hasWritable: true,
				enumerable: true, hasEnumerable: true,
				configurable: mutable, hasConfigurable: true,
			}, nil
		}
	}
	if r.objClass(o) == ClassStringWrapper {
		// A String object's characters are own properties, read-only and not
		// configurable: the object is a box round an immutable string, and its
		// length says the same.
		if s, ok := r.stringWrapperOf(o); ok {
			if key.IsIndex() && int(key.Index()) < r.strLen(s) {
				i := int(key.Index())
				return &propDesc{
					value: Str(r.unitString(s, i)), hasValue: true,
					writable: false, hasWritable: true,
					enumerable: true, hasEnumerable: true,
					configurable: false, hasConfigurable: true,
				}, nil
			}
			if key == atomLength && !r.objGetOwn(o, atomLength).ok() {
				return &propDesc{
					value: Int(r.strLen(s)), hasValue: true,
					writable: false, hasWritable: true,
					enumerable: false, hasEnumerable: true,
					configurable: false, hasConfigurable: true,
				}, nil
			}
		}
	}
	if r.objClass(o) == ClassArray && key == atomLength {
		// An array's length is synthesized rather than stored, but it is an own
		// property like any other and has to describe itself as one. It is
		// never enumerable and never configurable; only its writability can
		// change, which freezing and defineProperty do.
		return &propDesc{
			value: Uint32(r.objArrayLen(o)), hasValue: true,
			writable: r.objFlags(o)&objArrayLengthWritable != 0, hasWritable: true,
			enumerable: false, hasEnumerable: true,
			configurable: false, hasConfigurable: true,
		}, nil
	}
	if key.IsIndex() {
		if v, ok := r.objGetElem(o, key.Index()); ok {
			// A dense element is a plain data property with every attribute on.
			return &propDesc{
				value: v, hasValue: true,
				writable: true, hasWritable: true,
				enumerable: true, hasEnumerable: true,
				configurable: true, hasConfigurable: true,
			}, nil
		}
	}
	p := r.objGetOwnVisible(o, key)
	if !p.ok() {
		return nil, nil
	}
	d := &propDesc{
		enumerable: p.flags()&propEnumerable != 0, hasEnumerable: true,
		configurable: p.flags()&propConfigurable != 0, hasConfigurable: true,
	}
	if p.isAccessor() {
		a := p.getterSetter()
		d.hasGet, d.hasSet = true, true
		if a != 0 {
			d.getter, d.setter = r.accessorGetter(a), r.accessorSetter(a)
		}
		return d, nil
	}
	d.value, d.hasValue = p.value(), true
	if u := r.mappedArgument(o, key); u != 0 {
		d.value = r.getUpval(u)
	}
	d.writable, d.hasWritable = p.flags()&propWritable != 0, true
	return d, nil
}

// installProperty writes the descriptor, filling in from the existing property
// whatever the new one leaves unsaid.
func (r *Runtime) installProperty(o Object, key Atom, d *propDesc, cur *propDesc) error {
	// A descriptor that says nothing about the value defines one holding
	// undefined, so the starting point is undefined rather than the zero Value
	// -- which is the number zero.
	if key == atomLength && cur != nil && cur.isAccessor() {
		// Another getter in the pair leaves the layout as it is, but not
		// what the chains through o give a typed array's length
		// (plainLength).
		r.objShape(o).protoChanged()
	}
	merged := propDesc{value: Undefined}
	if cur != nil {
		merged = *cur
	}
	if d.hasEnumerable {
		merged.enumerable, merged.hasEnumerable = d.enumerable, true
	}
	if d.hasConfigurable {
		merged.configurable, merged.hasConfigurable = d.configurable, true
	}

	switch {
	case d.isAccessor():
		// Changing kind discards whatever the other kind held.
		if cur == nil || !cur.isAccessor() {
			merged.getter, merged.setter = 0, 0
			merged.value, merged.hasValue, merged.hasWritable = Undefined, false, false
			merged.writable = false
		}
		if d.hasGet {
			merged.getter = d.getter
		}
		if d.hasSet {
			merged.setter = d.setter
		}
		merged.hasGet, merged.hasSet = true, true
	case d.isData():
		if cur != nil && cur.isAccessor() {
			merged.hasGet, merged.hasSet = false, false
			merged.getter, merged.setter = 0, 0
			merged.value, merged.writable = Undefined, false
		}
		if d.hasValue {
			merged.value = d.value
		}
		if d.hasWritable {
			merged.writable = d.writable
		}
		merged.hasValue, merged.hasWritable = true, true
	case cur == nil:
		// A generic descriptor on a new property creates a data property
		// holding undefined.
		merged.value, merged.hasValue = Undefined, true
		merged.hasWritable = true
	}

	flags := propFlags(0)
	if merged.enumerable {
		flags |= propEnumerable
	}
	if merged.configurable {
		flags |= propConfigurable
	}

	if merged.hasGet || merged.hasSet {
		// Vacate any dense slot, which cannot hold an accessor.
		if key.IsIndex() && uint(key.Index()) < uint(len(r.objElems(o))) {
			r.objOwnElems(o)
			r.objMarkSparse(o)
			r.storeElem(o, key.Index(), elemHole)
		}
		r.objSetOwnRaw(o, key, r.newAccessor(merged.getter, merged.setter), flags|propAccessor)
		return nil
	}
	if merged.writable {
		flags |= propWritable
	}
	return r.defineOwnProp(o, key, merged.value, flags)
}

// setProtoOfChecked assigns a prototype, refusing a cycle.
//
// Without the check, `Object.setPrototypeOf(a, b)` where b already inherits
// from a makes a ring that every property lookup walks forever -- a hang the
// interpreter's interrupt check cannot reach, since the loop is in Go.
func (r *Runtime) setProtoOfChecked(o Object, proto Value) bool {
	if !r.objIsExtensible(o) || r.objFlags(o)&objImmutableProto != 0 {
		// Setting it to what it already is succeeds, since nothing changes.
		return r.SameValue(proto, r.protoValue(o))
	}
	if proto.IsObject() {
		for p := proto.Object(); p != 0; p = r.objProto(p) {
			if p == o {
				return false
			}
			// A proxy's prototype is whatever its trap says, which may not be
			// walkable here; the cycle it could form is its own problem.
			if r.proxyOf(p) != nil {
				break
			}
		}
	}
	return r.setProtoOf(o, proto)
}

// growArrayLength extends an array's length to cover a newly defined index.
func (r *Runtime) growArrayLength(o Object, i uint32) {
	if int64(i)+1 > int64(r.objArrayLen(o)) {
		r.objSetArrayLen(o, i+1)
	}
}

// defineArrayLength applies a descriptor to an array's length.
//
// Shortening deletes the elements beyond the new length, and stops at the first
// one that refuses to go -- leaving the length just above it, so that the array
// never claims to be shorter than what it still holds.
func (r *Runtime) defineArrayLength(o Object, d *propDesc) (bool, error) {
	if !d.hasValue {
		// Nothing to convert, so this is an ordinary redefinition of a
		// property that is never configurable and never enumerable.
		switch {
		case d.hasConfigurable && d.configurable, d.hasEnumerable && d.enumerable,
			d.isAccessor():
			return false, nil
		case r.objFlags(o)&objArrayLengthWritable == 0:
			// Non-configurable and non-writable: nothing about it may change,
			// and making it writable again is refused rather than ignored.
			return !(d.hasWritable && d.writable), nil
		case d.hasWritable && !d.writable:
			r.objClearFlags(o, objArrayLengthWritable)
		}
		return true, nil
	}

	// The value is converted twice, in this order, and both conversions are
	// observable: a value that does not survive the round trip is not a length.
	// Everything else about the descriptor is decided afterwards, since the
	// conversions can change what the array's length is and whether it may be
	// written at all.
	want, err := r.toUint32(d.value)
	if err != nil {
		return false, err
	}
	n, err := r.toNumber(d.value)
	if err != nil {
		return false, err
	}
	if float64(want) != n {
		return false, r.throwRangeError("invalid array length")
	}
	switch {
	case d.hasConfigurable && d.configurable, d.hasEnumerable && d.enumerable,
		d.isAccessor():
		return false, nil
	}
	if r.objFlags(o)&objArrayLengthWritable == 0 {
		// A non-writable length is also non-configurable, so nothing about it
		// may change: neither the value nor the writability the descriptor
		// asks for. Describing what is already there is still allowed.
		return want == r.objArrayLen(o) && !(d.hasWritable && d.writable), nil
	}
	reached := shrinkArray(o, want, r.atoms)
	r.objSetArrayLen(o, reached)
	// The writability change applies even when the shortening stopped short,
	// which is what stops a second attempt from getting any further.
	if d.hasWritable && !d.writable {
		r.objClearFlags(o, objArrayLengthWritable)
	}
	return reached == want, nil
}

// shrinkArray deletes an array's elements at or above a new length, highest
// first, and reports the length it actually reached.
//
// It stops at the first element that refuses to go, leaving the length just
// above it: an array never claims to be shorter than what it still holds. Only
// an index redefined as non-configurable can refuse, so the dense elements --
// which are configurable by construction -- always go.
func shrinkArray(o Object, newLen uint32, atoms *atomTable) uint32 {
	if newLen >= atoms.rt.objArrayLen(o) {
		return newLen
	}
	stop := newLen
	var keys []indexedAtom
	for _, p := range atoms.rt.objKeys(o) {
		if p.flags&propDeleted != 0 {
			continue
		}
		ix, ok := atoms.arrayIndex(p.key)
		if !ok || ix < newLen {
			continue
		}
		keys = append(keys, indexedAtom{p.key, ix})
	}
	sortIndexedAtoms(keys)
	for j := len(keys) - 1; j >= 0; j-- {
		p := atoms.rt.objGetOwn(o, keys[j].atom)
		if !p.ok() {
			continue
		}
		if p.flags()&propConfigurable == 0 {
			stop = keys[j].index + 1
			break
		}
		atoms.rt.objDeleteOwn(o, keys[j].atom)
	}
	return stop
}

// descriptorObject renders a descriptor as the object a trap is handed.
func (r *Runtime) descriptorObject(d *propDesc) Value {
	o := r.newObj(r.proto.object, ClassObject)
	set := func(name string, v Value) {
		r.objSetOwnRaw(o, r.atoms.intern(name), v, propDefault)
	}
	if d.hasValue {
		set("value", d.value)
	}
	if d.hasWritable {
		set("writable", Bool(d.writable))
	}
	if d.hasGet {
		set("get", objOrUndefined(d.getter))
	}
	if d.hasSet {
		set("set", objOrUndefined(d.setter))
	}
	if d.hasEnumerable {
		set("enumerable", Bool(d.enumerable))
	}
	if d.hasConfigurable {
		set("configurable", Bool(d.configurable))
	}
	return Obj(o)
}

func objOrUndefined(o Object) Value {
	if o == 0 {
		return Undefined
	}
	return Obj(o)
}

// setIntegrity implements Object.seal and Object.freeze.
//
// Both go through the object's own machinery rather than its property table: a
// proxy has none, and an object that refuses to make a property permanent has
// to say so rather than be quietly left alone. Sealing makes every property
// non-configurable; freezing also makes the data ones read-only.
func (r *Runtime) setIntegrity(o Object, freeze bool) error {
	// A function's name and length are synthesized on demand, and about to be
	// constrained, so they have to exist first.
	r.materializeFunctionProp(o, atomLength)
	// So are the globals built when first read.
	if o == r.global {
		for _, entry := range r.lazyGlobals {
			entry.settleNow(r)
		}
	}
	ok, err := r.preventExtensionsOf(o)
	if err != nil {
		return err
	}
	if !ok {
		return r.throwTypeError("cannot make this object non-extensible")
	}
	keys, err := r.ownKeysOf(o, true)
	if err != nil {
		return err
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.pinKeys(keys)
	for _, k := range keys {
		if err := r.tick(); err != nil {
			return err
		}
		d := &propDesc{configurable: false, hasConfigurable: true}
		if freeze {
			cur, err := r.ownPropDesc(o, k)
			if err != nil {
				return err
			}
			if cur == nil {
				continue
			}
			if cur.isData() {
				d.writable, d.hasWritable = false, true
			}
		}
		applied, err := r.defineProperty(o, k, d)
		if err != nil {
			return err
		}
		if !applied {
			return r.throwTypeError("cannot make property %q permanent", r.atoms.name(k))
		}
	}
	return nil
}

// testIntegrity implements Object.isSealed and Object.isFrozen.
func (r *Runtime) testIntegrity(o Object, frozen bool) (bool, error) {
	ext, err := r.isExtensibleOf(o)
	if err != nil {
		return false, err
	}
	if ext {
		return false, nil
	}
	keys, err := r.ownKeysOf(o, true)
	if err != nil {
		return false, err
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.pinKeys(keys)
	for _, k := range keys {
		if err := r.tick(); err != nil {
			return false, err
		}
		d, err := r.ownPropDesc(o, k)
		if err != nil {
			return false, err
		}
		if d == nil {
			continue
		}
		if d.configurable {
			return false, nil
		}
		if frozen && d.isData() && d.writable {
			return false, nil
		}
	}
	return true, nil
}

// preventExtensionsOf makes an object non-extensible, asking a proxy's trap
// when the object is one.
func (r *Runtime) preventExtensionsOf(o Object) (bool, error) {
	if p := r.proxyOf(o); p != nil {
		return r.proxyPreventExtensions(p)
	}
	if !r.canPreventExtensions(o) {
		return false, nil
	}
	// Dense elements cannot express attributes, so an object about to have
	// them constrained moves them into the property table first.
	if len(r.objElems(o)) > 0 {
		if err := r.elemsToProps(o); err != nil {
			return false, err
		}
	}
	r.objClearFlags(o, objExtensible)
	return true, nil
}

// elemsToProps moves the dense elements of o into its property table. Where the host
// stops it on the way it takes back what it has moved: o is as it was.
func (r *Runtime) elemsToProps(o Object) error {
	elems, sparse := r.objElems(o), r.objFlags(o)&objHasSparseElements // gcroot: o has them
	for i, el := range elems {
		if isHole(el) {
			continue
		}
		r.objSetOwnRaw(o, r.atoms.indexAtom(uint32(i)), el, propDefault)
		if err := r.tickAt(i); err != nil {
			for j := i; j >= 0; j-- {
				if !isHole(elems[j]) {
					r.objDeleteOwn(o, r.atoms.indexAtom(uint32(j)))
				}
			}
			if sparse == 0 {
				r.objClearFlags(o, objHasSparseElements)
			}
			return err
		}
	}
	r.objMarkSparse(o)
	r.objClearFlags(o, objSharedElems)
	r.objSetElems(o, nil)
	return nil
}

// createDataProperty defines a property the caller promised to create, so a
// define the object refuses is an error rather than something to ignore.
func (r *Runtime) createDataProperty(o Object, key Atom, val Value, flags propFlags) error {
	ok, err := r.defineProperty(o, key, &propDesc{
		value: val, hasValue: true,
		writable: flags&propWritable != 0, hasWritable: true,
		enumerable: flags&propEnumerable != 0, hasEnumerable: true,
		configurable: flags&propConfigurable != 0, hasConfigurable: true,
	})
	if err != nil {
		return err
	}
	if !ok {
		return r.throwTypeError("cannot define property %q", r.atoms.name(key))
	}
	return nil
}

// defineHalfAccessorChecked is defineHalfAccessor through the checked define,
// so that a key the object will not part with is reported.
func (r *Runtime) defineHalfAccessorChecked(o Object, key Atom, fn Object, getter bool,
	flags propFlags) error {
	d := &propDesc{
		enumerable: flags&propEnumerable != 0, hasEnumerable: true,
		configurable: flags&propConfigurable != 0, hasConfigurable: true,
	}
	if getter {
		d.getter, d.hasGet = fn, true
	} else {
		d.setter, d.hasSet = fn, true
	}
	ok, err := r.defineProperty(o, key, d)
	if err != nil {
		return err
	}
	if !ok {
		return r.throwTypeError("cannot define property %q", r.atoms.name(key))
	}
	return nil
}
