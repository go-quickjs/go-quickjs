package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// This file implements the property access semantics: the [[Get]], [[Set]],
// [[HasProperty]] and [[Delete]] internal methods, including the prototype
// chain walk, accessor invocation, and the exotic behaviour of arrays, string
// wrappers and the arguments object.

// GetProp returns the value of a property, walking the prototype chain and
// invoking a getter if it finds one.
//
// receiver is the value `this` takes inside a getter. It differs from the
// object being searched when a getter is inherited, which is what lets a
// prototype accessor read the properties of the instance it was called on.
func (r *Runtime) getProp(obj Object, key Atom, receiver Value) (Value, error) {
	// The walk a built-in's look for a method is, nearly always: of objects
	// whose names are in small tables, the scan of each written out
	// (shape.find). getPropFrom takes over at an object that is anything else.
	// It is a function of its own so that this one has all it needs in
	// registers. Nothing here allocates or runs a script before the walk ends:
	// what it goes through is held as the object it began at is, by the caller.
	if key.IsIndex() {
		return r.getPropFrom(obj, key, receiver)
	}
	tabled := uint64(classesOfTables)
	if key <= atomPrototype || key == atomCaller {
		tabled = classesOfTablesAlone
	}
	for o := obj; o != 0; {
		h := r.head(o)
		if tabled>>(headClass(h)&63)&1 == 0 {
			return r.getPropFrom(o, key, receiver)
		}
		s := r.headShape(h)
		if s == nil {
			return Undefined, nil
		}
		if s.index != nil {
			return r.getPropIndexed(h, s, key, receiver)
		}
		for i, k := range s.keys[:r.refs.PropsLen(h)] {
			if k.key == key {
				if k.flags&(propPrivate|propDeleted) != 0 {
					return r.getPropFrom(o, key, receiver)
				}
				v := r.headVal(h, int32(i))
				if k.flags&propAccessor != 0 {
					return r.getAccessor(v, receiver)
				}
				return v, nil
			}
		}
		o = r.headProto(h, s)
	}
	return Undefined, nil
}

// classesOfTables has a bit for each class whose objects have the names in
// their table and no other, but for length, name, prototype and caller, which
// getExoticNamed answers of an array, a String object and a function;
// classesOfTablesAlone, for each that has no name beside its table at all.
const (
	classesOfTables = 1<<(ClassCursor+1) - 1 -
		(1<<ClassTypedArray | 1<<ClassProxy | 1<<ClassModuleNamespace)
	classesOfTablesAlone = classesOfTables - (1<<ClassArray | 1<<ClassFunction | 1<<ClassStringWrapper)
)

// getPropIndexed is getProp from the object of the header h, whose table, of the
// layout s, is large enough to have an index. The walk goes on in getPropFrom,
// for it may meet any number of such objects.
//
//go:noinline
func (r *Runtime) getPropIndexed(h *heap.ObjectHeader, s *shape, key Atom, receiver Value) (Value, error) {
	i := s.find(int(r.refs.PropsLen(h)), key)
	if i < 0 || s.keys[i].flags&propPrivate != 0 {
		return r.getPropFrom(r.headProto(h, s), key, receiver)
	}
	v := r.headVal(h, i)
	if s.keys[i].flags&propAccessor != 0 {
		return r.getAccessor(v, receiver)
	}
	return v, nil
}

// getAccessor reads the accessor v, a property's value, for receiver: one with
// no getter reads as undefined.
func (r *Runtime) getAccessor(v, receiver Value) (Value, error) {
	g, _, ok := r.accessorOf(v)
	if !ok || g == 0 {
		return Undefined, nil
	}
	return r.callScriptMethod(Obj(g), receiver, nil)
}

// getPropFrom is getProp of any object, key and property.
func (r *Runtime) getPropFrom(obj Object, key Atom, receiver Value) (Value, error) {
	for o := obj; o != 0; {
		h := r.head(o)
		cls := headClass(h)
		if cls != ClassObject {
			// A proxy intercepts the operation before anything else happens,
			// including the rest of the prototype walk, since the trap decides
			// what the chain even is. That holds wherever in the chain it is
			// reached, not only when it is where the lookup started.
			switch cls {
			case ClassProxy:
				if p := r.proxyOf(o); p != nil {
					return r.proxyGet(p, key, receiver)
				}
			case ClassModuleNamespace:
				if err := r.touchDeferred(o, key); err != nil {
					return Undefined, err
				}
			}
		}
		// Dense elements come first, since an array index is the hottest key.
		if key.IsIndex() {
			if v, ok := r.objGetElem(o, key.Index()); ok {
				return v, nil
			}
			// A class with exotic index behaviour handles indices not present
			// in its dense storage. An ordinary object has none, which is the
			// common case and worth not asking about.
			if cls != ClassObject {
				if v, ok, err := r.getExoticIndex(o, key.Index()); ok || err != nil {
					return v, err
				}
			}
		} else if cls != ClassObject {
			if v, ok, err := r.getExoticNamed(o, key, receiver); ok || err != nil {
				return v, err
			}
		}

		// Read past the calls above, which may have given o another layout.
		s := r.headShape(h)
		// A mapped arguments object is left out whole: its indices name
		// parameters, and only the binding knows what they hold now.
		//
		// One search answers both: a miss goes straight on to the prototype,
		// which is where a method is, rather than asking the table again.
		if headFlags(h)&objMappedArguments == 0 {
			i := s.find(int(r.refs.PropsLen(h)), key)
			if i < 0 || s.keys[i].flags&propPrivate != 0 {
				o = r.headProto(h, s)
				continue
			}
			v := r.headVal(h, i)
			if s.keys[i].flags&propAccessor == 0 {
				return v, nil
			}
			return r.getAccessor(v, receiver)
		}
		if p := r.objGetOwnVisible(o, key); p.ok() {
			if p.isAccessor() {
				return r.getAccessor(p.value(), receiver)
			}
			if u := r.mappedArgument(o, key); u != 0 {
				return r.getUpval(u), nil
			}
			return p.value(), nil
		}
		o = r.headProto(h, s)
	}
	return Undefined, nil
}

// getExoticNamed handles the named properties that some classes synthesize
// rather than store, of o, met by a read from receiver.
func (r *Runtime) getExoticNamed(o Object, key Atom, receiver Value) (Value, bool, error) {
	h := r.head(o)
	switch headClass(h) {
	case ClassArray:
		if key == atomLength {
			return Uint32(r.objArrayLen(o)), true, nil
		}
	case ClassStringWrapper:
		if key == atomLength {
			if s, ok := r.stringWrapperOf(o); ok {
				return Int(r.strLen(s)), true, nil
			}
		}
	case ClassTypedArray:
		if key == atomLength {
			// The getter's answer with no call of it, where the read is from
			// the typed array itself and would run a realm's own. Any other
			// goes on to the table and up the chain.
			if t, ok := r.objData(o).(*typedArrayData); ok && receiver.IsObject() && receiver.Object() == o {
				if n, ok := r.typedLength(o, t); ok {
					return Int(n), true, nil
				}
			}
			return Undefined, false, nil
		}
		// A numeric key is answered from the buffer or not at all. It is never
		// looked for up the prototype chain, which is what stops
		// Uint8Array.prototype[1.5] from being visible through an instance.
		if ix := r.typedArrayIndex(o, key); ix.numeric {
			if !ix.valid {
				return Undefined, true, nil
			}
			return r.objData(o).(*typedArrayData).getElem(ix.i), true, nil
		}
	case ClassFunction:
		// name and length are materialized on first read rather than created
		// with every function, since most functions are never asked.
		if fd, _ := r.refs.Payload(h).(*funcData); fd != nil {
			if key == atomCaller {
				r.materializeCaller(o)
			}
			if !fd.propsMaterialized {
				switch key {
				case atomLength:
					if r.headFind(h, atomLength) < 0 {
						return Int(int(fd.length)), true, nil
					}
				case atomName:
					if r.headFind(h, atomName) < 0 {
						return r.nameValue(o, fd), true, nil
					}
				}
			}
			// .prototype is an object rather than a value, so it is built
			// rather than synthesized: whoever asks first gets an object the
			// next reader has to see too.
			if key == atomPrototype && fd.protoPending {
				r.materializeFunctionProto(o)
			}
		}
	}
	return Undefined, false, nil
}

// materializeFunctionProp creates a function's name and length, its prototype
// or its caller as real own properties, so that anything looking at the
// property table rather than reading through getProp finds them.
//
// They are synthesized on demand rather than created with every function -- a
// program makes far more functions than it inspects -- but a descriptor query,
// a redefinition or an ownKeys walk has to see the same property a read does.
func (r *Runtime) materializeFunctionProp(o Object, key Atom) {
	if r.objClass(o) != ClassFunction {
		return
	}
	if key == atomPrototype {
		r.materializeFunctionProto(o)
		return
	}
	if key == atomCaller {
		r.materializeCaller(o)
		return
	}
	if key != atomName && key != atomLength {
		return
	}
	fd := r.objFn(o)
	if fd == nil || fd.propsMaterialized {
		return
	}
	// Both are created together, because the synthesized reads stop as soon as
	// either exists -- one of them is a flag on the function, not on the
	// property. They are non-writable, non-enumerable and configurable, which
	// is what lets a script rename a function with defineProperty, or delete
	// the name outright, but not assign to it.
	//
	// They go at the front of the table rather than the end, because that is
	// where they would have been: a function is built with its length and its
	// name before anything else -- a prototype, a static member -- is added. A
	// class whose static member is called "length" depends on this, since
	// redefining a property leaves it where it was.
	var head [2]Property
	n := 0
	if !r.objGetOwn(o, atomLength).ok() {
		head[n] = Property{key: atomLength, value: Int(int(fd.length)), flags: propConfigurable}
		n++
	}
	if !r.objGetOwn(o, atomName).ok() {
		head[n] = Property{key: atomName, value: r.nameValue(o, fd), flags: propConfigurable}
		n++
	}
	r.objPrependProps(o, head[:n])
	r.ownFn(o).propsMaterialized = true
}

// toNumericForElement coerces a value as writing it to a typed array would,
// and discards it.
//
// A write outside the array stores nothing, but the coercion still happens:
// the specification orders it before the range check, and a valueOf on the
// value being written can see that it did.
func (r *Runtime) toNumericForElement(o Object, v Value) (Value, error) {
	t, ok := r.objData(o).(*typedArrayData)
	if !ok {
		return Undefined, nil
	}
	if t.info().big {
		_, err := r.toBigIntOperand(v)
		return Undefined, err
	}
	_, err := r.toNumber(v)
	return Undefined, err
}

// getExoticIndex handles index reads that are not backed by dense storage.
func (r *Runtime) getExoticIndex(o Object, idx uint32) (Value, bool, error) {
	switch r.objClass(o) {
	case ClassStringWrapper:
		if s, ok := r.stringWrapperOf(o); ok && int(idx) < r.strLen(s) {
			return Str(r.unitString(s, int(idx))), true, nil
		}
	case ClassTypedArray:
		// A typed array's elements live in its buffer, so an index never
		// reaches the property table.
		if t, ok := r.objData(o).(*typedArrayData); ok {
			if t.storage().detached {
				return Undefined, true, nil
			}
			return t.getElem(int(idx)), true, nil
		}
	}
	return Undefined, false, nil
}

// getValueProp reads a property from any value, boxing a primitive so that
// "abc".length and (5).toFixed work without materializing a wrapper object.
func (r *Runtime) getValueProp(v Value, key Atom) (Value, error) {
	var p Object
	switch v.Kind() {
	case KindObject:
		return r.getProp(v.Object(), key, v)

	case KindString:
		s := v.String()
		// length and indices are answered directly from the string, avoiding
		// the wrapper entirely.
		if key == atomLength {
			return Int(r.strLen(s)), nil
		}
		if key.IsIndex() {
			i := int(key.Index())
			if i < r.strLen(s) {
				return Str(r.unitString(s, i)), nil
			}
			return r.stringPast(v, key)
		}
		p = r.proto.str

	case KindNumber:
		p = r.proto.number
	case KindBool:
		p = r.proto.boolean
	case KindSymbol:
		return r.getProp(r.proto.symbol, key, v)
	case KindBigInt:
		return r.getProp(r.proto.bigint, key, v)
	default:
		// null and undefined have no properties at all.
		return Undefined, r.throwTypeError("cannot read property %q of %s",
			r.atoms.name(key), v.Kind())
	}
	if d, ok := r.primData(p, key, v); ok {
		return d, nil
	}
	return r.getProp(p, key, v)
}

// stringPast is v[key], v a string and key an index at or past its end:
// no character's, so the read goes on up String.prototype's chain as any
// other key's does, a getter there given v itself. A program that reads a
// string to its end asks this once a string, and nothing up the chain has
// an index in nearly all of them, which each object's elements and table
// say without a search for the key.
func (r *Runtime) stringPast(v Value, key Atom) (Value, error) {
	p := r.proto.str
	if len(r.objElems(p)) == 0 && r.objNoIndexKeys(p) && r.noneIndexed(r.objProto(p)) {
		return Undefined, nil
	}
	return r.getProp(p, key, v)
}

// primEntry is where a property of a primitive's prototype was found: the
// prototype, its shape then, and the property's place in its table.
type primEntry struct {
	key   Atom
	idx   int32
	proto Object
	shape *shape
}

// primData is a data property of the primitive v that is its prototype's, p --
// what `s.slice` and `n.toFixed` read -- or undefined for one known to be nowhere
// on the chain; it reports false where the property is to be looked up. A method
// is read again and again from the same few prototypes, whose tables are large,
// so where one was found is remembered, by key, for as long as the prototype
// keeps the shape it had: a built-in prototype's shape is its own, replaced at
// every change to its layout, so a property added, deleted or made an accessor is
// noticed. Only a data property of p itself is remembered; anything else is
// looked up.
func (r *Runtime) primData(p Object, key Atom, v Value) (Value, bool) {
	if t := r.primAbsent; t != nil {
		if a := &t[key&63]; a.key == key && a.proto == p && a.cell != nil && a.cell.valid {
			return Undefined, true
		}
	}
	e := &r.primProps[key&63]
	h := r.head(p)
	s := r.headShape(h)
	if e.key == key && e.proto == p && e.shape == s && s != nil {
		if verifyShapes {
			r.checkShape(p)
			if want, err := r.getProp(p, key, v); err != nil || !want.sameBits(r.headVal(h, e.idx)) {
				panic("primitive property cache disagrees with lookup for " + r.atoms.name(key))
			}
		}
		return r.headVal(h, e.idx), true
	}
	if s != nil && s.unique && !s.loose && !r.shapes.building && !key.IsIndex() && key != atomLength {
		if i := s.find(int(r.refs.PropsLen(h)), key); i >= 0 && s.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) == 0 {
			*e = primEntry{key: key, idx: i, proto: p, shape: remember(s)}
			return r.headVal(h, i), true
		}
		if r.primAbsentOn(p, key) {
			return Undefined, true
		}
	}
	return Undefined, false
}

// primAbsentEntry is a key found nowhere on proto's chain, as long as the
// chain's cell is valid: a read of it of any primitive of the prototype is
// undefined -- a render's type.defaultProps of every element whose type is
// a tag's name, which had walked String.prototype's large table and
// Object.prototype's at each.
type primAbsentEntry struct {
	// Not comparable: no equality function is made for its type, whose
	// code, laid out among the generics, moved them (Realm's primAbsent).
	_     [0]func()
	key   Atom
	proto Object
	cell  *protoCell
}

// primAbsentOn reports whether key, neither an index nor length, is found
// nowhere on p's chain, of shaped prototypes of classes whose tables are
// all there is to them for such a key -- String.prototype's, a String
// wrapper's, answers only indices and length of its own -- and if so
// remembers it with the chain's cell (primAbsent).
func (r *Runtime) primAbsentOn(p Object, key Atom) bool {
	for o := p; o != 0; {
		h := r.head(o)
		s := r.headShape(h)
		if cls := headClass(h); s == nil || s.loose ||
			cls != ClassObject && (!shapeClass(cls) && cls != ClassStringWrapper || r.objSynthesizes(o, key)) ||
			s.find(int(r.refs.PropsLen(h)), key) >= 0 {
			return false
		}
		o = r.headProto(h, s)
	}
	cell := r.chainCell(p)
	if cell == nil {
		return false
	}
	if r.primAbsent == nil {
		r.primAbsent = new([64]primAbsentEntry)
	}
	r.primAbsent[key&63] = primAbsentEntry{key: key, proto: p, cell: cell}
	return true
}

// setProp assigns a property, honouring setters found on the prototype chain
// and the non-writability of inherited data properties.
// The bool says whether the assignment happened, which Reflect.set reports and
// a sloppy-mode assignment ignores.
func (r *Runtime) setProp(obj Object, key Atom, val Value, receiver Value, strict bool) (bool, error) {
	// Almost every assignment writes to the object it was found on, so the
	// question of where the value lands is settled once rather than per step.
	var rcv Object
	if receiver.IsObject() {
		rcv = receiver.Object()
	}

	// An array's own length, set to a number that is a length, on a dense
	// array whose length may be written: what defineArrayLength does, without
	// the walk to it. Dense elements are all configurable, so a truncation
	// never stops short, and converting a number runs nothing. Anything else
	// -- a value that is not a length is a RangeError -- goes the long way.
	h := r.head(obj)
	cls := headClass(h)
	if key == atomLength && rcv == obj && cls == ClassArray && val.IsNumber() &&
		headFlags(h)&(objArrayLengthWritable|objHasSparseElements) == objArrayLengthWritable && r.objNoIndexKeys(obj) {
		vn := val.Number()
		if n := uint32(vn); float64(n) == vn {
			r.objSetArrayLen(obj, n)
			return true, nil
		}
	}

	// Overwriting a property an ordinary object already has, on itself, is
	// what most assignments are, and the walk below establishes for each step
	// what this settles once: no proxy, no exotic own property, no receiver in
	// between, and a plain writable data property to write to.
	if rcv == obj && cls == ClassObject {
		s := r.headShape(h)
		if key.IsIndex() && r.recordable(obj) {
			if r.setRecordOrdinary(obj, key, val) {
				return true, nil
			}
		} else if i := s.find(int(r.refs.PropsLen(h)), key); i >= 0 {
			if s.keys[i].flags&(propPrivate|propAccessor|propUninit|propWritable) == propWritable {
				if s.unique {
					r.written(obj, i, val)
				}
				r.storeProp(obj, i, val)
				return true, nil
			}
		} else if headFlags(h)&objExtensible != 0 && (key.IsIndex() && len(r.objElems(obj)) == 0 && r.noneIndexed(r.headProto(h, s)) ||
			!key.IsIndex() && r.noneHas(r.headProto(h, s), key)) {
			r.objAppendProp(obj, Property{key: key, flags: propDefault, value: val})
			return true, nil
		}
	}

	// Overwriting an element an array has, on itself, is what its methods do
	// over and over. A dense element is always a writable data property, so
	// the chain is not asked; and nothing runs from the look at the header to
	// the store, which takes the element's place from it. Elements shared with
	// another array, or bound to arguments, go the long way (objSetElem).
	if rcv == obj && cls == ClassArray && key.IsIndex() && headFlags(h)&(objMappedArguments|objSharedElems) == 0 {
		if i := key.Index(); i < r.refs.ElemsLen(h) && !isHole(Value(r.refs.Elem(h, i))) {
			r.heap.StoreElem(r.refs.ElemsStore(h), i, val.HeapValue())
			return true, nil
		}
	}
	return r.setPropWalk(obj, key, val, receiver, strict)
}

// setPropWalk is setProp but for what that settles without a walk: right for
// any assignment, and the way of one that setProp's look at the object and its
// chain has not settled. It is a function of its own for setProp's sake, which
// is left with a small frame.
//
//go:noinline
func (r *Runtime) setPropWalk(obj Object, key Atom, val Value, receiver Value, strict bool) (bool, error) {
	var rcv Object
	if receiver.IsObject() {
		rcv = receiver.Object()
	}
	h := r.head(obj)
	cls := headClass(h)
	// Walk the chain looking for an accessor or a non-writable data property,
	// either of which changes what a plain assignment does. A proxy anywhere
	// along it decides the rest for itself.
	for o := obj; o != 0; o = r.headProto(h, r.headShape(h)) {
		if o != obj {
			h = r.head(o)
			cls = headClass(h)
			if key.IsIndex() && cls <= ClassArray && r.unindexed(h, r.headShape(h)) {
				// A prototype with no element and no index in its table, as
				// Array.prototype and Object.prototype are, has nothing to say
				// about one: no setter, nothing read-only.
				continue
			}
		}
		switch cls {
		case ClassProxy:
			if p := r.proxyOf(o); p != nil {
				return r.proxySet(p, key, val, receiver, strict)
			}
		case ClassModuleNamespace:
			// A namespace refuses every assignment, whatever the key names and
			// whether or not it has it: what a module exports is the module's
			// to change. It answers for a receiver that inherits from it too,
			// which is why this is in the walk rather than before it.
			return false, r.assignFailed(key, strict,
				"cannot assign to %q of a module namespace")
		}
		if key.IsIndex() {
			if uint(key.Index()) < uint(len(r.objElems(o))) && !isHole(r.objElems(o)[key.Index()]) {
				// A dense element is always a writable data property, so the
				// assignment lands here.
				if o == obj && rcv == obj {
					r.objSetElem(o, key.Index(), val)
					return true, nil
				}
				break
			}
		}
		// A function's name and length are synthesized rather than stored, so
		// the walk would not otherwise find them -- and they are non-writable,
		// which is what makes `f.name = "x"` silently do nothing. An ordinary
		// object synthesizes nothing, which is the common case and worth not
		// asking about.
		if cls == ClassFunction {
			if key == atomCaller {
				r.materializeFunctionProp(o, key)
			}
			if key == atomName || key == atomLength {
				if fd := r.objFn(o); fd != nil && !fd.propsMaterialized {
					return false, r.assignFailed(key, strict,
						"cannot assign to read-only property %q")
				}
			}
			// A .prototype not built yet is an own property all the same, so
			// it is built before the walk looks for one: assigning to it must
			// overwrite that property rather than create a fresh, enumerable
			// one.
			if key == atomPrototype {
				r.materializeFunctionProto(o)
			}
		}
		// The other synthesized own properties -- an array's length, a string
		// wrapper's characters, a typed array's elements -- are own properties
		// too, so the walk stops at them rather than looking for a setter
		// further up that they shadow.
		if cls != ClassObject && r.hasExoticOwn(o, key) {
			// A typed array over an immutable buffer refuses every numeric
			// key, in range or not and whoever the receiver is, and without
			// converting the value: nothing could be written anyway.
			if cls == ClassTypedArray && r.typedArrayImmutable(o) &&
				r.typedArrayIndex(o, key).numeric {
				return false, r.assignFailed(key, strict,
					"cannot assign to %q of a typed array over an immutable ArrayBuffer")
			}
			if o == obj && rcv == obj {
				return r.createOwnProp(o, key, val, strict)
			}
			if cls == ClassStringWrapper || cls == ClassArray && headFlags(h)&objArrayLengthWritable == 0 {
				// A String object's length and characters, and the length
				// of a frozen array, are read-only, so no write from an
				// object that inherits them, or with another receiver,
				// makes one of its own.
				return false, r.assignFailed(key, strict,
					"cannot assign to read-only property %q")
			}
			if cls == ClassTypedArray {
				if ix := r.typedArrayIndex(o, key); ix.numeric && !ix.valid {
					// A numeric key naming no element of the view is dropped
					// even when the write arrived through something else: the
					// view owns every numeric key, so there is nothing for the
					// receiver to shadow. The value is still coerced when the
					// view is the receiver, since that is the view's own write
					// rather than one passing through it.
					if rcv == o {
						_, err := r.toNumericForElement(o, val)
						return err == nil, err
					}
					return true, nil
				}
			}
			break
		}
		s := r.headShape(h)
		i := s.find(int(r.refs.PropsLen(h)), key)
		if i < 0 || s.keys[i].flags&propPrivate != 0 {
			continue
		}
		if s.keys[i].isAccessor() {
			_, setter, ok := r.accessorOf(r.headVal(h, i))
			if !ok || setter == 0 {
				return false, r.assignFailed(key, strict,
					"cannot assign to %q, which has only a getter")
			}
			_, err := r.callScriptMethod(Obj(setter), receiver, []Value{val})
			return err == nil, err
		}
		if s.keys[i].flags&propWritable == 0 {
			return false, r.assignFailed(key, strict,
				"cannot assign to read-only property %q")
		}
		if o == obj && rcv == obj {
			r.written(o, i, val)
			r.storeProp(o, i, val)
			if u := r.mappedArgument(o, key); u != 0 {
				r.storeUpval(u, val)
			}
			return true, nil
		}
		// An inherited writable data property is shadowed by a new own
		// property rather than modified in place, and so is one reached
		// through a receiver that is not the object holding it.
		break
	}

	// The assignment lands on the receiver, which is the object itself unless
	// something forwarded to it -- a prototype's setter, or a proxy with no set
	// trap. A receiver that is not the object defines the property through its
	// own machinery, which may be a trap.
	if rcv == 0 {
		// A primitive receiver has nowhere to put it.
		return false, r.assignFailed(key, strict, "cannot create property %q on a primitive")
	}
	if rcv != obj {
		return r.setOnReceiver(rcv, key, val, strict)
	}
	return r.createOwnProp(obj, key, val, strict)
}

// noneHas reports whether no object of a chain has a property named key, all
// of them being ordinary objects, which have no property they do not store.
//
// As getProp's, its walk has the scan of a small table written out, and leaves
// a larger one, which most chains end with, to a function of its own
// (noneHasFrom).
func (r *Runtime) noneHas(o Object, key Atom) bool {
	for o != 0 {
		h := r.head(o)
		if headClass(h) != ClassObject {
			return false
		}
		s := r.headShape(h)
		if s == nil {
			return true
		}
		if s.index != nil {
			return r.noneHasFrom(o, key)
		}
		for _, k := range s.keys[:r.refs.PropsLen(h)] {
			if k.key == key && k.flags&propDeleted == 0 {
				return false
			}
		}
		o = r.headProto(h, s)
	}
	return true
}

// noneHasFrom is noneHas of any chain.
func (r *Runtime) noneHasFrom(o Object, key Atom) bool {
	for o != 0 {
		h := r.head(o)
		s := r.headShape(h)
		if headClass(h) != ClassObject || s.find(int(r.refs.PropsLen(h)), key) >= 0 {
			return false
		}
		o = r.headProto(h, s)
	}
	return true
}

// noneIndexed reports whether no object of a chain, ordinary objects and
// arrays all, has an element or an index key.
func (r *Runtime) noneIndexed(o Object) bool {
	for o != 0 {
		h := r.head(o)
		if headFlags(h)&objElemsWatched != 0 {
			return true // nor has what is above it (elemsWatch)
		}
		s := r.headShape(h)
		if cls := headClass(h); cls != ClassObject && cls != ClassArray {
			return false
		}
		if f := headFlags(h); s != nil && s.index != nil { // unindexed
			if f&objElemRecord != 0 || f&objHasExt != 0 && r.refs.ElemsLen(h) != 0 || s.index.indexKeys {
				return false
			}
		} else if !r.unindexed(h, s) {
			return false
		}
		o = r.headProto(h, s)
	}
	return true
}

// setOnReceiver completes an assignment that landed on an object other than the
// one the property was found on.
//
// It goes through the receiver's own define machinery rather than writing into
// its table, because the receiver may be a proxy, and the operation it performs
// is a define rather than a set: an inherited property is shadowed by a new own
// one rather than written through.
func (r *Runtime) setOnReceiver(rcv Object, key Atom, val Value, strict bool) (bool, error) {
	cur, err := r.ownPropDesc(rcv, key)
	if err != nil {
		return false, err
	}
	if cur != nil {
		if cur.isAccessor() || (cur.hasWritable && !cur.writable) {
			return false, r.assignFailed(key, strict,
				"cannot assign to read-only property %q")
		}
		ok, err := r.defineProperty(rcv, key, &propDesc{value: val, hasValue: true})
		if err != nil || ok {
			return ok, err
		}
		return false, r.assignFailed(key, strict, "cannot assign to property %q")
	}
	ok, err := r.defineProperty(rcv, key, &propDesc{
		value: val, hasValue: true,
		writable: true, hasWritable: true,
		enumerable: true, hasEnumerable: true,
		configurable: true, hasConfigurable: true,
	})
	if err != nil || ok {
		return ok, err
	}
	return false, r.assignFailed(key, strict, "cannot create property %q")
}

// assignFailed reports an assignment that did not happen, which is an error in
// strict mode and silence otherwise.
func (r *Runtime) assignFailed(key Atom, strict bool, format string) error {
	if strict {
		return r.throwTypeError(format, r.atoms.name(key))
	}
	return nil
}

// hasExoticOwn reports whether a key names one of the own properties a class
// synthesizes rather than stores.
func (r *Runtime) hasExoticOwn(o Object, key Atom) bool {
	switch r.objClass(o) {
	case ClassArray:
		return key == atomLength
	case ClassStringWrapper:
		s, ok := r.stringWrapperOf(o)
		if !ok {
			return false
		}
		return key == atomLength || (key.IsIndex() && int(key.Index()) < r.strLen(s))
	case ClassTypedArray:
		// A view's length is a getter on the prototype rather than one of its
		// own properties, so nothing here shadows it -- and a property a script
		// defines under that name does.
		//
		// Every numeric key belongs to the view, whether or not it names an
		// element: one that does not is dropped rather than looked for on the
		// prototype.
		return r.typedArrayIndex(o, key).numeric
	}
	return false
}

// mappedArgument returns the parameter an index of a mapped arguments object
// aliases, or nil when there is none.
//
// The alias normally lives in dense storage, where getElem and setElem answer
// for it; this is for the property table, which an index redefined with
// attributes moves to.
func (r *Runtime) mappedArgument(o Object, key Atom) upvalue {
	if r.objFlags(o)&objMappedArguments == 0 || !key.IsIndex() {
		return 0
	}
	return r.objArgumentBinding(o, key.Index())
}

// createOwnProp adds a new own data property, applying the exotic rules of
// arrays and respecting extensibility.
//
// The bool says whether the property was actually written, which Reflect.set
// reports and a sloppy assignment ignores; in strict mode a refusal is an error
// instead.
func (r *Runtime) createOwnProp(o Object, key Atom, val Value, strict bool) (bool, error) {
	// A typed array's numeric writes go into its buffer. One that names no
	// element is dropped rather than added, which is what makes a typed array
	// fixed -- and that covers a["-0"] and a["1.5"] as much as a[5].
	if r.objClass(o) == ClassTypedArray {
		if ix := r.typedArrayIndex(o, key); ix.numeric {
			if !ix.valid && !ix.integral {
				// The value is still coerced, which a valueOf can observe. The
				// write counts as having happened: a typed array owns every
				// numeric key, in range or not.
				_, err := r.toNumericForElement(o, val)
				return err == nil, err
			}
			// An integer index is written through the element's own
			// conversion, which checks the index only once it is done: a
			// valueOf that grows the buffer can bring an index into bounds,
			// and one that shrinks it can take it out.
			err := r.setElem(r.objData(o).(*typedArrayData), ix.i, val)
			return err == nil, err
		}
	}
	if r.objClass(o) == ClassArray {
		if key == atomLength {
			// An array's length is synthesized rather than stored, so the walk
			// that would have found a non-writable property did not.
			if r.objFlags(o)&objArrayLengthWritable == 0 {
				return false, r.assignFailed(key, strict,
					"cannot assign to read-only property %q")
			}
			// What follows is a define, conversions and all: the value is
			// coerced twice before anything is decided, and a value that
			// watches -- and makes the length non-writable while it is being
			// watched -- can tell.
			ok, err := r.defineArrayLength(o, &propDesc{value: val, hasValue: true})
			if err != nil || ok {
				return ok, err
			}
			return false, r.assignFailed(key, strict,
				"cannot assign to read-only property %q")
		}
		// The largest indices are spelled out rather than carried in the atom,
		// and they are indices of the array all the same.
		if ix, ok := r.atoms.arrayIndex(key); ok {
			// The element is new -- a hole is no element -- so an array that
			// may not be extended refuses it wherever it would go, and one
			// whose length may not change refuses it at or past the end.
			if !r.objIsExtensible(o) {
				if strict {
					return false, r.throwTypeError("cannot add a property to a non-extensible array")
				}
				return false, nil
			}
			if ix >= r.objArrayLen(o) && r.objFlags(o)&objArrayLengthWritable == 0 {
				return false, r.assignFailed(atomLength, strict,
					"cannot assign to read-only property %q")
			}
			if r.objSetElem(o, ix, val) {
				return true, nil
			}
			if r.stopped != nil {
				return false, r.stopped
			}
			if r.densifyAdd(o, ix, val) {
				return true, nil
			}
			r.objNoteArrayIndex(o, ix)
		}
	} else if key.IsIndex() && uint(key.Index()) <= uint(len(r.objElems(o))) && len(r.objElems(o)) > 0 &&
		r.objIsExtensible(o) {
		// A non-array that already has dense storage keeps using it, if it
		// may gain the element at all.
		if r.objSetElem(o, key.Index(), val) {
			return true, nil
		}
		if r.stopped != nil {
			return false, r.stopped
		}
	}

	// A string wrapper's length and its characters are synthesized too, and
	// none of them may be written.
	if r.objClass(o) == ClassStringWrapper {
		if s, ok := r.stringWrapperOf(o); ok {
			if key == atomLength || (key.IsIndex() && int(key.Index()) < r.strLen(s)) {
				return false, r.assignFailed(key, strict,
					"cannot assign to read-only property %q")
			}
		}
	}

	if !r.objIsExtensible(o) {
		if strict {
			return false, r.throwTypeError("cannot add property %q to a non-extensible object",
				r.atoms.name(key))
		}
		return false, nil
	}
	r.objSetOwnRaw(o, key, val, propDefault)
	return true, nil
}

// setValueProp assigns through a value.
func (r *Runtime) setValueProp(v Value, key Atom, val Value, strict bool) error {
	if v.IsObject() {
		_, err := r.setProp(v.Object(), key, val, v, strict)
		return err
	}
	return r.setPrimProp(v, key, val, strict)
}

// setPrimProp assigns to a property of a primitive.
//
// A primitive has nowhere of its own to put a property, but the prototype
// its wrapper would inherit from may have a setter for the name, or have a
// proxy above it, and that runs with the primitive itself as the receiver.
// Only when nothing on the chain takes the value does the assignment fail,
// silently in sloppy mode and with a TypeError in strict. The wrapper itself
// is seen by nobody, so none is made: the walk begins at the prototype, once
// a string has answered for its length and its characters, the only
// properties of its own a wrapper has. A name found nowhere on the chain is
// remembered as it is for reads (primAbsent).
func (r *Runtime) setPrimProp(v Value, key Atom, val Value, strict bool) error {
	var p Object
	switch v.Kind() {
	case KindString:
		if key == atomLength || key.IsIndex() && int(key.Index()) < r.strLen(v.String()) {
			return r.assignFailed(key, strict, "cannot assign to read-only property %q")
		}
		p = r.proto.str
	case KindNumber:
		p = r.proto.number
	case KindBool:
		p = r.proto.boolean
	case KindSymbol:
		p = r.proto.symbol
	case KindBigInt:
		p = r.proto.bigint
	default:
		return r.throwTypeError("cannot set property %q of %s",
			r.atoms.name(key), v.Kind())
	}
	if r.primAbsentKnown(p, key) ||
		!key.IsIndex() && key != atomLength && r.shapes != nil && !r.shapes.building && r.primAbsentOn(p, key) {
		return r.assignFailed(key, strict, "cannot create property %q on a primitive")
	}
	_, err := r.setProp(p, key, val, v, strict)
	return err
}

// primAbsentKnown reports whether key is remembered as found nowhere on p's
// chain (primAbsent), which is as it was.
func (r *Runtime) primAbsentKnown(p Object, key Atom) bool {
	t := r.primAbsent
	if t == nil {
		return false
	}
	a := &t[key&63]
	return a.key == key && a.proto == p && a.cell != nil && a.cell.valid
}

// hasProp implements the `in` operator, walking the prototype chain.
func (r *Runtime) hasProp(o Object, key Atom) bool {
	// A trap may throw, which this signature cannot report. Callers that can
	// report use hasPropErr; this form is for the ones that cannot, where
	// treating a failed trap as absence is the only available answer.
	res, _ := r.hasPropErr(o, key)
	return res
}

// hasPropErr is hasProp with the error a proxy trap may produce.
//
// The `in` operator and Reflect.has both go through it, because a trap that
// violates an invariant has to be reported rather than turned into a false.
func (r *Runtime) hasPropErr(o Object, key Atom) (bool, error) {
	if r.objClass(o) == ClassTypedArray {
		// A numeric key is answered from the buffer and the walk stops there,
		// so a property of the same name on the prototype is not visible
		// through an instance.
		if ix := r.typedArrayIndex(o, key); ix.numeric {
			return ix.valid, nil
		}
	}
	for o != 0 {
		h := r.head(o)
		cls := headClass(h)
		if cls <= ClassArray && !key.IsIndex() {
			// Named properties are in the shape, apart from array length.
			s := r.headShape(h)
			if key == atomLength && cls == ClassArray {
				return true, nil
			}
			if i := s.find(int(r.refs.PropsLen(h)), key); i >= 0 && s.keys[i].flags&propPrivate == 0 {
				return true, nil
			}
			o = r.headProto(h, s)
			continue
		}
		switch cls {
		case ClassProxy:
			if p := r.proxyOf(o); p != nil {
				return r.proxyHas(p, key)
			}
		case ClassModuleNamespace:
			if err := r.touchDeferred(o, key); err != nil {
				return false, err
			}
		}
		if r.hasOwnProp(o, key) {
			return true, nil
		}
		o = r.headProto(h, r.headShape(h))
	}
	return false, nil
}

// globalSlot is where a global object that is no proxy has a name in its
// table, or -1: where the site last found it, while the name is still there,
// or else where findOwn finds it, which the site then remembers.
func (r *Runtime) globalSlot(env Object, site *propCache, name Atom) int32 {
	if i := uint(site.idx); i < uint(int(r.objValn(env))) {
		if p := r.objShape(env).keys[i]; p.key == name && p.flags&propDeleted == 0 {
			return int32(i)
		}
	}
	if r.objClass(env) == ClassProxy {
		return -1
	}
	i := r.objFindOwn(env, name)
	if i >= 0 {
		r.noteGlobalSlot(site, env, i)
	}
	return i
}

func (r *Runtime) noteGlobalSlot(site *propCache, env Object, i int32) {
	site.idx = i
	r.cacheGlobal(site, env)
}

func (r *Runtime) hasOwnGlobal(env Object, site *propCache, name Atom) bool {
	if r.objClass(env) != ClassObject {
		return false
	}
	i := r.globalSlot(env, site, name)
	return i >= 0 && r.objShape(env).keys[i].flags&propPrivate == 0
}

// hasOwnProp reports whether the object itself has the property.
func (r *Runtime) hasOwnProp(o Object, key Atom) bool {
	if h := r.head(o); headClass(h) == ClassObject && !key.IsIndex() {
		// Most: what its table says (objGetOwnVisible), its header read once.
		s := r.headShape(h)
		i := s.find(int(r.refs.PropsLen(h)), key)
		return i >= 0 && s.keys[i].flags&propPrivate == 0
	}
	if key == atomCaller && r.owesCaller(o) {
		// Not put in the table for the asking, which would move the values
		// there: native code asks (ssa.GoHas) by a call it takes to write
		// nothing, and reads the cells of values it has read again after it.
		return true
	}
	if r.objClass(o) == ClassTypedArray {
		// A numeric key is present exactly while it names an element, never in
		// the property table.
		if ix := r.typedArrayIndex(o, key); ix.numeric {
			return ix.valid
		}
	}
	if key.IsIndex() {
		if _, ok := r.objGetElem(o, key.Index()); ok {
			return true
		}
		if r.objClass(o) == ClassStringWrapper {
			if s, ok := r.stringWrapperOf(o); ok && int(key.Index()) < r.strLen(s) {
				return true
			}
		}
	}
	if key == atomLength {
		switch r.objClass(o) {
		case ClassArray, ClassStringWrapper:
			return true
		case ClassFunction:
			if fd := r.objFn(o); fd == nil || !fd.propsMaterialized {
				return true
			}
		}
	}
	if key == atomName && r.objClass(o) == ClassFunction {
		if fd := r.objFn(o); fd == nil || !fd.propsMaterialized {
			return true
		}
	}
	if key == atomPrototype && r.objClass(o) == ClassFunction {
		if fd := r.objFn(o); fd != nil && fd.protoPending {
			return true
		}
	}
	return r.objGetOwnVisible(o, key).ok()
}

// deleteExotic is what a class of o's other than an ordinary object's, cls,
// has to say of a delete of key, done, and what the delete comes to: a
// proxy's trap, and the properties a class makes rather than stores. A
// function's name and length are first made properties, which can be
// deleted.
func (r *Runtime) deleteExotic(o Object, cls Class, key Atom, strict bool) (done, ok bool, err error) {
	switch cls {
	case ClassProxy:
		if p := r.proxyOf(o); p != nil {
			ok, err = r.proxyDelete(p, key, strict)
			return true, ok, err
		}
	case ClassModuleNamespace:
		if err := r.touchDeferred(o, key); err != nil {
			return true, false, err
		}
	case ClassTypedArray:
		// An element cannot be removed: the buffer has a slot for it whatever
		// the script says. A numeric key that names no element is absent
		// already, so deleting it succeeds trivially.
		if ix := r.typedArrayIndex(o, key); ix.numeric {
			if ix.valid {
				if strict {
					return true, false, r.throwTypeError(
						"cannot delete an element of a typed array")
				}
				return true, false, nil
			}
			return true, true, nil
		}
	case ClassArray, ClassStringWrapper:
		// A property a class synthesizes rather than stores cannot be
		// removed: an array's length and a string wrapper's characters are
		// all there for as long as the object is.
		if r.hasExoticOwn(o, key) {
			return true, false, r.assignFailed(key, strict,
				"cannot delete non-configurable property %q")
		}
	case ClassFunction:
		// A function's name and length are configurable, so they can be
		// deleted -- but only once they exist as real properties rather than
		// as something synthesized on every read.
		r.materializeFunctionProp(o, key)
	}
	return false, false, nil
}

// deleteProp implements the delete operator.
func (r *Runtime) deleteProp(o Object, key Atom, strict bool) (bool, error) {
	h := r.head(o)
	if cls := headClass(h); cls != ClassObject {
		if done, ok, err := r.deleteExotic(o, cls, key, strict); done {
			return ok, err
		}
	}
	if key.IsIndex() {
		i := key.Index()
		if headFlags(h)&objHasExt != 0 && i < r.refs.ElemsLen(h) && !isHole(Value(r.refs.Elem(h, i))) {
			// Deleting leaves a hole wherever it happens, including at the
			// end: an array's length is a number rather than a count of what
			// is present, so `delete a[a.length - 1]` does not shorten it.
			r.objOwnElems(o)
			r.storeElem(o, i, elemHole)
			r.objUnmapArgument(o, i)
			return true, nil
		}
		if headFlags(h)&objElemRecord != 0 && r.recordDelete(o, i) {
			return true, nil
		}
	}
	ok := r.objDeleteOwn(o, key)
	if !ok && strict {
		return false, r.throwTypeError("cannot delete non-configurable property %q",
			r.atoms.name(key))
	}
	return ok, nil
}

// defineOwnProp implements Object.defineProperty for a data property.
func (r *Runtime) defineOwnProp(o Object, key Atom, val Value, flags propFlags) error {
	// A function's name and length are synthesized, and a define that lands on
	// one has to find it where it would have been rather than append it.
	r.materializeFunctionProp(o, key)
	if r.objFlags(o)&objMappedArguments != 0 && key.IsIndex() {
		i := key.Index()
		if u := r.objArgumentBinding(o, i); u != 0 {
			r.storeUpval(u, val)
			if flags&propWritable == 0 {
				r.objUnmapArgument(o, i)
			}
		}
	}
	if r.objClass(o) == ClassArray && key.IsIndex() && flags == propDefault &&
		(r.objFlags(o)&objHasSparseElements == 0 || !r.objGetOwn(o, key).ok()) {
		if r.objSetElem(o, key.Index(), val) {
			return nil
		}
		if r.stopped != nil {
			return r.stopped
		}
		if r.densifyAdd(o, key.Index(), val) {
			return nil
		}
		r.objMarkSparse(o)
	}
	// A dense element being redefined with non-default attributes must move out
	// of dense storage, which cannot express attributes.
	if key.IsIndex() && uint(key.Index()) < uint(len(r.objElems(o))) && flags != propDefault {
		i := key.Index()
		r.objOwnElems(o)
		r.objMarkSparse(o)
		r.storeElem(o, i, elemHole)
	}
	r.objSetOwnRaw(o, key, val, flags)
	return nil
}

// defineAccessor installs a getter or setter half, merging with an existing
// accessor for the same key so that `get x` and `set x` combine.
func (r *Runtime) defineAccessor(o Object, key Atom, getter, setter Object, flags propFlags) {
	flags |= propAccessor
	// A function's name and length are synthesized, and an accessor replacing
	// one belongs where it would have been.
	r.materializeFunctionProp(o, key)
	// Dense storage holds plain values and cannot express an accessor, so an
	// index being turned into one has to leave it. Everything that reads a
	// dense element takes it as a data property with default attributes, which
	// would otherwise shadow the accessor being defined here.
	if key.IsIndex() && uint(key.Index()) < uint(len(r.objElems(o))) {
		r.objMarkSparse(o)
		r.storeElem(o, key.Index(), elemHole)
		r.objUnmapArgument(o, key.Index())
	}
	if p := r.objGetOwnVisible(o, key); p.ok() && p.isAccessor() {
		if a := p.getterSetter(); a != 0 {
			if getter != 0 {
				r.accessorSetGetter(a, getter)
			}
			if setter != 0 {
				r.accessorSetSetter(a, setter)
			}
			p.setFlags(flags)
			return
		}
	}
	r.objSetOwnRaw(o, key, r.newAccessor(getter, setter), flags)
}

// toArrayLength converts a value assigned to an array's length, rejecting
// anything that is not an exact unsigned 32-bit integer.
func (r *Runtime) toArrayLength(v Value) (uint32, error) {
	n, err := r.toNumber(v)
	if err != nil {
		return 0, err
	}
	u := uint32(n)
	if float64(u) != n {
		return 0, r.throwRangeError("invalid array length")
	}
	return u, nil
}

// toElementValue converts a value to what a typed array's elements hold, which
// is a BigInt for the 64-bit integer kinds and a Number for the rest.
//
// A method that writes one value to many elements converts it once, which a
// valueOf that counts its calls can see.
func (r *Runtime) toElementValue(t *typedArrayData, v Value) (Value, error) {
	if t.info().big {
		return r.toBigIntOperandVal(v)
	}
	n, err := r.toNumber(v)
	if err != nil {
		return Undefined, err
	}
	return Float(n), nil
}

// plainOwn is a property read answered by the object itself: an ordinary
// object, whose table is small enough to scan, holding the name as a plain
// data property. Anything else -- another class, an index, an accessor, a
// property further up -- reports false, for getValueProp to answer. It is
// small enough to be inlined where the interpreter reads a property.
// plainOwnAt is plainOwn, also giving where in the table the property is.
func (r *Runtime) plainOwnAt(o Object, key Atom) (Value, int32, bool) {
	h := r.head(o)
	if headClass(h) != ClassObject {
		return Undefined, 0, false
	}
	s := r.headShape(h)
	i := s.find(int(r.refs.PropsLen(h)), key)
	if i < 0 {
		return Undefined, 0, false
	}
	return r.headVal(h, i), i, s.keys[i].flags&(propAccessor|propPrivate|propDeleted) == 0
}

func (r *Runtime) plainOwn(o Object, key Atom) (Value, bool) {
	h := r.head(o)
	if headClass(h) != ClassObject {
		return Undefined, false
	}
	s := r.headShape(h)
	if s == nil || s.index != nil {
		return Undefined, false
	}
	for i, p := range r.headKeys(h, s) {
		if p.key == key {
			return r.headVal(h, int32(i)), p.flags&(propAccessor|propPrivate|propDeleted) == 0
		}
	}
	return Undefined, false
}

// callScriptMethod calls a known callable, an accessor or a disposer.
// A script function takes the direct callback path of a cached access.
// Keep the framed call at the depth limit and when metering.
func (r *Runtime) callScriptMethod(method, receiver Value, args []Value) (Value, error) {
	if r.frameDepth < r.maxFrames && r.meter == nil {
		if fd := r.objFn(method.Object()); fd != nil && fd.closure != nil {
			return r.callDirect(method, receiver, args)
		}
	}
	return r.call(method, receiver, args)
}
