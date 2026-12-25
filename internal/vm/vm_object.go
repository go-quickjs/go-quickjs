package vm

import (
	"math"
	"slices"
	"unsafe"
)

// Class identifies an object's exotic behaviour. Most objects are ClassObject
// and behave ordinarily; the rest have internal slots or overridden property
// semantics that the interpreter must know about.
type Class uint8

const (
	ClassObject Class = iota
	ClassArray
	ClassFunction
	ClassError
	ClassArguments
	ClassBooleanWrapper
	ClassNumberWrapper
	ClassStringWrapper
	ClassSymbolWrapper
	ClassBigIntWrapper
	ClassDate
	ClassRegExp
	ClassMap
	ClassSet
	ClassWeakMap
	ClassWeakSet
	ClassIteratorHelper
	ClassIteratorWrap
	ClassWeakRef
	ClassFinalizationRegistry
	ClassPromise
	ClassGenerator
	ClassAsyncGenerator
	ClassArrayBuffer
	ClassDataView
	ClassTypedArray
	ClassProxy
	ClassIterator
	ClassMathObject
	// ClassModuleNamespace is the object `import * as ns` produces, whose
	// properties are a module's exports and nothing else.
	ClassModuleNamespace
	ClassJSONObject
	// ClassCursor is a loop's cursor (iterObject), which only the VM
	// reaches: it never has properties, so it is past the classes that
	// have a root layout (shapeTree's roots).
	ClassCursor
)

// propFlags holds a property's attributes.
type propFlags uint8

const (
	propWritable propFlags = 1 << iota
	propEnumerable
	propConfigurable
	// propAccessor marks a property whose value slot holds an *accessor rather
	// than a data value.
	propAccessor
	// propDeleted marks a slot vacated by delete. Slots are tombstoned rather
	// than removed so that the index map stays valid and enumeration order is
	// preserved for the properties that remain.
	propDeleted
	// propPrivate marks a private class member. Private members are stored as
	// ordinary properties under a key that source cannot spell, but they are
	// not properties in the language's sense: they are invisible to
	// enumeration, to Object.getOwnPropertyNames, to JSON, and to `in`. Only
	// the private accessors reach them.
	propPrivate
	// propNamespaceExport marks a module namespace's export. It is stored as an
	// accessor, because an export is live, but it reports as a data property:
	// what a module exports is a value, not a way of computing one.
	propNamespaceExport
	// propUninit marks a binding still in its temporal dead zone. Only a
	// module's top-level lexical bindings need it: everything else in a dead
	// zone is a frame slot, where the uninitialized value alone says so.
	propUninit
)

// propDefault is the attribute set for an ordinary assignment.
const propDefault = propWritable | propEnumerable | propConfigurable

// accessor holds the getter and setter of an accessor property.
type accessor struct {
	getter *Object
	setter *Object
}

// Property is one own property of an object, as a value: what is added to
// an object, or read from one. An object keeps its properties' keys and
// attributes in its shape (propKey) and only their values itself
// (Object.vals).
//
// An accessor stores its getter and setter in an *accessor hung off the value's
// reference field, so that the common data property costs no more than a
// value.
type Property struct {
	key   Atom
	flags propFlags
	value Value
}

func (p *Property) isAccessor() bool { return p.flags&propAccessor != 0 }

func (p *Property) getterSetter() *accessor {
	return p.value.accessorPair()
}

// propKey is a property's key and attributes, which its object's shape keeps
// for it (shape.keys). Its layout is shapeEdge's.
type propKey struct {
	key   Atom
	flags propFlags
}

func (k propKey) isAccessor() bool { return k.flags&propAccessor != 0 }

// ownProp is an object's own property, as getOwn finds it: its value is the
// object's, at i, and its key and attributes the object's shape's. An i of
// -1 is none.
type ownProp struct {
	o *Object
	i int32
}

func (p ownProp) ok() bool                { return p.i >= 0 }
func (p ownProp) value() Value            { return p.o.vals()[p.i] }
func (p ownProp) flags() propFlags        { return p.o.shape.keys[p.i].flags }
func (p ownProp) isAccessor() bool        { return p.flags()&propAccessor != 0 }
func (p ownProp) getterSetter() *accessor { return p.value().accessorPair() }

// setValue changes the property's value, which its layout does not settle.
func (p ownProp) setValue(v Value) { p.o.vals()[p.i] = v }

// setFlags changes the property's attributes, and so its object's layout.
func (p ownProp) setFlags(flags propFlags) { p.o.setFlagsAt(p.i, flags) }

// objFlags holds per-object booleans. Native code reads the low byte's
// (abi.Encoding's FlagSparse, FlagHTMLDDA, FlagExtensible,
// FlagLengthWritable, FlagExt and FlagData); the high byte's are the VM's
// alone.
type objFlags uint16

const (
	objExtensible objFlags = 1 << iota
	// objArrayLengthWritable tracks whether an array's length is writable,
	// which Object.defineProperty can turn off.
	objArrayLengthWritable
	// objHasSparseElements marks an array that has fallen back to storing
	// elements as ordinary properties.
	objHasSparseElements
	// objMappedArguments marks a sloppy-mode arguments object whose indices
	// alias the parameters they were passed to, so that writing one is visible
	// through the other.
	objMappedArguments
	// objHasExt marks an object whose allocation carries an objectExt, right
	// after it (ext): an array, a function, any exotic object, and an
	// ordinary one made with the room for internal slots (newObjectExt).
	objHasExt
	// objHasData marks an object whose side fields have internal slots
	// (objectExt's data): any with side fields but an array, whose own
	// (arrayExt) have none.
	objHasData
	// objHTMLDDA is Annex B's [[IsHTMLDDA]] slot, which the web's document.all
	// has: typeof says "undefined", ToBoolean says false, and == says it
	// equals null and undefined. Everything else sees an ordinary object.
	objHTMLDDA
	// objSharedElems marks an array whose dense elements are an array
	// literal's constants, which every array the literal made shares
	// (sharedLiteral): what writes an element, or the storage in place,
	// first gives the array a copy of its own (ownElems). Reading needs no
	// test, which is why the flag is in the low byte with the ones native
	// code tests, beside objMappedArguments, which the same writes test:
	// one mask for both (abi.Encoding's FlagShared).
	objSharedElems
	// objEvalVars marks the object holding the bindings a direct eval declared
	// in a frame. It sits on the scope chain like a `with` object, but it is
	// not one a script can reach: a call through it has no receiver.
	objEvalVars
	// objImmutableProto marks an object whose prototype can never be changed,
	// however extensible it is. Object.prototype is one: the root of every
	// ordinary chain cannot be given a parent without making the chain cyclic
	// for the whole realm at once.
	objImmutableProto
	// objProtoMet marks an object that has been the prototype of one made
	// with it (rootIn, firstRoot): the objects made after that start from
	// the roots kept on its own layout.
	objProtoMet
	// objPolyProto marks an object whose prototype is in its table's first
	// value, under the hidden key atomProtoSlot, rather than in its layout:
	// the first ordinary object made on a prototype, which shares the
	// runtime's layouts of such objects whatever its prototype is
	// (polyproto.go). Native code reads it too (abi.Encoding's
	// FlagPoly).
	objPolyProto
	// objInlineProps marks an object whose properties are still in the room
	// its own allocation carries for its first few. Grown past it, they move
	// to a slice of their own, and the room is cleared as they leave: it is
	// part of the object, and what it still held would stay reachable for as
	// long as the object is -- a node's old links, and through them every
	// node a linked structure has let go of since.
	objInlineProps
	// objGlobalBindings marks a realm's global object, whose bindings
	// native code reads at their positions in its table, trusting the
	// shape tree's globalEpoch to say none has moved, changed its
	// attributes or gone: layoutChanged counts each change of it there.
	objGlobalBindings
	// objElemsWatched marks a realm's Array.prototype and Object.prototype
	// while its no-elements protector holds (elemsWatch): neither has an
	// element, sparse elements or an index in its table, and the first's
	// prototype is the second, whose is none. What gives either one breaks
	// the protector first (elemsBroken), and the code that depends on it,
	// as V8's NoElementsProtector is invalidated where an element is added
	// to an initial array prototype or Object.prototype. The fast paths
	// that add an element without asking (appendElem, createIndexed)
	// refuse an object it marks, and leave the store to setElem.
	objElemsWatched
	// objElemRecord marks an ordinary object that keeps its plain index
	// keys in a record of its own, under its private key atomElemsSlot,
	// rather than in its table (ordelems.go).
	objElemRecord
)

// linearScanLimit is the property count below which lookup scans the keys
// instead of consulting a map.
//
// Most objects are small, and for a handful of properties a linear scan over a
// contiguous slice of 8-byte keys beats a map probe: it touches one cache line
// and needs no hashing. The index map is built only once an object grows past
// this.
const linearScanLimit = 8

// Object is a JavaScript object.
//
// It is four words, 32 bytes: its prototype is its layout's (shape.proto),
// or, for the first ordinary object made on a prototype, its table's first
// value (objPolyProto), and what only some objects have is after it in their
// allocation (objectExt), so that an object of two properties in its own
// allocation is 64 bytes, a size class below the 80 it took. The class, flags and
// mark come first: native code takes a field at offset 0 for one the
// encoding does not have (abi.Encoding), and the property values' pointer
// and the shape must not be at it.
type Object struct {
	// Nothing compares two objects' headers, and a type that holds one
	// would otherwise have an equality function of its own laid out among
	// vm's code (layouteq.txt).
	_     [0]func()
	class Class
	// recRoom is, on an object with a record of its index keys of one
	// word (ordelems_word.go), the room its values have; it fills what
	// would be padding.
	recRoom uint8
	flags   objFlags
	// mark is the memory meter's, which it sets on an object it has counted
	// (processMark on one it never counts); it fills what would be padding.
	mark uint16
	// recAt and recBlock are, on an object made with room for a record of
	// its index keys in its own allocation (newRecordBlock), where that
	// room starts, past recAt values' room from the first, and how many
	// values it holds; recBlock is 0 on any other. They fill what would be
	// padding.
	recAt, recBlock uint8

	// valp holds the values of the named and symbol-keyed properties in
	// insertion order, which is the order enumeration must report them in:
	// valn of them, in room for valc, which vals makes a slice of and
	// setVals sets: a pointer and two 32-bit counts rather than a slice's
	// three words. A table never comes near 2^32 values, which would be
	// 64 GiB of them.
	valp       *Value
	valn, valc uint32
	// shape is the table's layout: its keys and their attributes, at the
	// values' positions, and the object's prototype; an identity a property
	// cache can remember, unless it is loose; and the table's lookup index.
	// See vm_shape.go. An object with properties or a prototype always has
	// one. Whatever changes the table's keys, their order or their
	// attributes keeps it right: appendProp and layoutChanged.
	shape *shape
}

// objectExt is the part of an object only some objects have (ext).
//
// An object whose kind needs it -- an array, a function, a Date, any
// exotic object -- has it in its own allocation, right after the Object
// (embedExt), where objHasExt says it is: the header has no pointer to it,
// which keeps an ordinary object, the commonest, a word smaller. An
// ordinary object that will carry internal slots is made with one
// (newObjectExt); one made without never gets one, and an object that
// becomes a WeakMap's key keeps its entries elsewhere (newWeakMapRefs).
//
// Native code reads an ext at a fixed offset from its object (abi.Encoding's
// ObjectExt).
type objectExt struct {
	// elems holds dense array elements. Arrays and other index-keyed objects
	// keep their elements here rather than in the property table, so that
	// a[i] is a slice index rather than a map lookup.
	elems []Value

	// data carries the internal slots of an exotic object: *funcData for a
	// function, *regexpData for a RegExp, and so on. It is nil for an ordinary
	// object. An array's side fields have none (arrayExt).
	data any
}

// arrayExt is an array's side fields: its elements where objectExt has
// them, and, where objectExt has its data, which an array has none of, its
// length once sparse -- 16 bytes fewer, which makes an array of four
// elements in its own allocation 128 bytes, a size class below the 144 it
// took. objHasData is clear on an array: nothing reads the data its side
// fields do not have (dataOf, setData).
type arrayExt struct {
	elems []Value

	// arrayLen is an array's length once it stops being dense. It cannot be
	// derived from the keys present at that point, because a length may be far
	// beyond the highest index -- `a.length = 4294967295` leaves no keys at all
	// -- and because an array is not required to have its last index present.
	arrayLen uint32
	// densifyAt is, on a sparse array, what densify's measure of it, twice
	// its dense elements and five times its table's keys, has to reach
	// before densify looks at it again (densify.go). It fills what would
	// be padding.
	densifyAt uint32
}

// valsHeader is a slice's header, which vals assembles from an object's
// pointer and counts.
type valsHeader struct {
	p    *Value
	n, c int
}

// vals is the object's property values, a slice of the room valp points to.
// It is the slice the object held before its counts were 32 bits: made in
// registers, with no check beyond what indexing it makes.
func (o *Object) vals() []Value {
	return *(*[]Value)(unsafe.Pointer(&valsHeader{o.valp, int(o.valn), int(o.valc)}))
}

// setVals makes s the object's property values.
func (o *Object) setVals(s []Value) {
	o.valp, o.valn, o.valc = unsafe.SliceData(s), uint32(len(s)), uint32(cap(s))
}

// setRoom makes the object's property values none, in room for c of them
// at p: the room its allocation keeps for them beside it.
func (o *Object) setRoom(p *Value, c int) { o.valp, o.valn, o.valc = p, 0, uint32(c) }

// valAt is the object's i-th property value, for an i its caller knows is
// below valn -- an index of its keys, which are as many -- and so reads it
// with no check, which costs an inlined caller less than indexing vals.
func (o *Object) valAt(i int) Value {
	return *(*Value)(unsafe.Add(unsafe.Pointer(o.valp), uintptr(i)*unsafe.Sizeof(Value{})))
}

// appendVal appends v to the object's property values. Where they have
// room for it, which adding a property makes sure of first, it is a store
// and a count, as append of a slice in place is: the pointer is not written
// again, and so has no write barrier.
func (o *Object) appendVal(v Value) {
	if n := o.valn; n < o.valc {
		*(*Value)(unsafe.Add(unsafe.Pointer(o.valp), uintptr(n)*unsafe.Sizeof(Value{}))) = v
		o.valn = n + 1
		return
	}
	o.growVals(v)
}

// growVals appends v to property values that have no room left for it.
//
//go:noinline
func (o *Object) growVals(v Value) { o.setVals(append(o.vals(), v)) }

// embedExt gives o the ext its allocation carries, which must be right
// after it: that is where ext finds it.
func (o *Object) embedExt(e *objectExt) {
	if uintptr(unsafe.Pointer(e)) != uintptr(unsafe.Pointer(o))+unsafe.Sizeof(Object{}) {
		panic("vm: an embedded ext not right after its object")
	}
	o.flags |= objHasExt | objHasData
}

// embedArrayExt is embedExt for an array's side fields, which have no data.
func (o *Object) embedArrayExt(e *arrayExt) {
	if uintptr(unsafe.Pointer(e)) != uintptr(unsafe.Pointer(o))+unsafe.Sizeof(Object{}) {
		panic("vm: an embedded ext not right after its object")
	}
	o.flags |= objHasExt
}

// arrayExt is the side fields of o, an array.
//
// It is the address of a field of the struct o's allocation is, not
// unsafe.Add(o, 32): a field's address is a *T to the compiler, which Go
// 1.27's loop invariant pass leaves where the program computes it, as it
// must for any &p.f under an if p != nil. unsafe.Add's sum is an
// unsafe.Pointer, which the pass takes for a scalar and moves out of an
// innermost loop, out of the branch that guards it, wherever its operands
// are defined outside the loop and the sum is used as an address -- passed
// to a call or, under -d=checkptr, to checkptr's check -- rather than
// folded into a load: on the path where o is nil, or has no side fields,
// the slot it is spilled to then holds nil+32, or a pointer past o's
// allocation, live across the loop's calls, and a stack's copy or a
// collection throws (invalid pointer found on stack). extAt and dataExtAt
// are still unsafe.Add; internal/cmd/hoistcheck finds each sum the pass
// moves, theirs included, and fails for one it does not know to have its
// object wherever the loop is entered.
func (o *Object) arrayExt() *arrayExt {
	return &(*arrayExtObject)(unsafe.Pointer(o)).side
}

// setData sets o's internal slots, which its side fields must have room
// for: not an array's, nor an ordinary object's made without side fields.
func (o *Object) setData(d any) { *o.dataSlot() = d }

// dataSlot is where o's internal slots are, which it must have.
func (o *Object) dataSlot() *any {
	if o.flags&objHasData == 0 {
		panic("vm: internal slots given an object with no room for them")
	}
	return &o.dataExtAt().data
}

// extElems is the part every object's side fields begin with, an array's
// (arrayExt) and the others' (objectExt) alike: what is read through it is
// there in either, where an objectExt laid over an array's would reach past
// the end of its allocation.
type extElems struct {
	elems []Value
}

// ext is o's side fields, or nil if its allocation has none.
func (o *Object) ext() *extElems {
	if o.flags&objHasExt == 0 {
		return nil
	}
	return o.extAt()
}

// extAt is the side fields of o, which has them: an array's, a function's,
// those of an object of any class but ClassObject. Go 1.27 can compute its
// sum before the branch that guards it (arrayExt says when): call it only
// where o has side fields wherever the innermost loop around the call is
// entered, or read what it reaches before the loop.
func (o *Object) extAt() *extElems {
	return (*extElems)(unsafe.Add(unsafe.Pointer(o), unsafe.Sizeof(Object{})))
}

// dataExtAt is the side fields of o, which has internal slots in them
// (objHasData): any but an array's. What extAt says of loops holds for it.
func (o *Object) dataExtAt() *objectExt {
	return (*objectExt)(unsafe.Add(unsafe.Pointer(o), unsafe.Sizeof(Object{})))
}

// extOf is o's ext, which it must have: an object of any class but
// ClassObject has one from the start, and an ordinary object one only if it
// was made with it (newObjectExt).
func (o *Object) extOf() *extElems {
	if o.flags&objHasExt == 0 {
		panic("vm: an object made without the side fields it is given")
	}
	return o.extAt()
}

// elemsOf is o's dense elements: none without an ext.
func (o *Object) elemsOf() []Value {
	if o.flags&objHasExt != 0 {
		return o.extAt().elems
	}
	return nil
}

// dataOf is o's internal slots: nil without them, an array's included.
func (o *Object) dataOf() any {
	if o.flags&objHasData != 0 {
		return o.dataExtAt().data
	}
	return nil
}

// weakMapRefsOf is o's values in the WeakMaps it is a key of: nil if it has
// never been one.
func (o *Object) weakMapRefsOf() *weakMapRefs {
	if o.valn == 0 {
		return nil
	}
	return o.heldWeakMapRefs()
}

// heldWeakMapRefs is weakMapRefsOf of an object with properties, apart so
// that weakMapRefsOf, which an object of none answers at once, is inlined.
// The holder is most often the last property, an object being given fewer
// properties once it is a key than it was before: that one is asked first.
func (o *Object) heldWeakMapRefs() *weakMapRefs {
	n := int(o.valn) - 1
	if o.shape.keys[n].key != atomWeakMapRefs {
		n = int(o.findOwn(atomWeakMapRefs))
		if n < 0 {
			return nil
		}
	}
	v := o.valAt(n)
	return (*weakMapRefs)(v.ref)
}

// newWeakMapRefs gives o, which has none, its values in the WeakMaps it is
// a key of, empty, in a private property, h (takeHolder), which an object
// closed to new properties is given as well: being a key is not a property
// of it. The maps' weak reference is to the record, which nothing but the
// key reaches and so goes when it does (weakmap.go). The property's value
// is the record itself (weakMapRefsSlot), no object: the memory meter
// visits the record through the key (weakMapRefsOf), and a walk of the
// key's values sees nothing to follow.
func (o *Object) newWeakMapRefs(h *weakMapRefs) *weakMapRefs {
	v := Value{num: mkTag(KindUninitialized, weakMapRefsSlot), ref: unsafe.Pointer(h)}
	o.appendProp(Property{key: atomWeakMapRefs, flags: propPrivate, value: v})
	return h
}

// maxHoleRun is the longest run of holes an array writes into its dense
// elements; a longer one makes it sparse.
const maxHoleRun = 1024

// newObject returns a bare object with the given prototype and class.
func newObject(proto *Object, class Class) *Object {
	flags := objExtensible
	if class == ClassArray {
		// An array's length is synthesized rather than stored, so its
		// writability is a flag rather than a property attribute, and every
		// array starts with it writable.
		flags |= objArrayLengthWritable
	}
	if class == ClassObject {
		if polyable[struct{}](proto) {
			return newPolyObject[struct{}](proto, 1)
		}
		return &Object{shape: rootFor(class, proto), class: class, flags: flags}
	}
	return newObjectExt(proto, class, flags)
}

// newCreated is the object Object.create makes of a prototype, made as
// newObject makes one, with room for the properties the objects made on
// it before came to have (outgrowProps), up to maxSlack: an object made
// on a shared prototype and then given its properties one by one had
// grown its table at each of them, as V8 sizes them by the map's slack
// while Object.create carries no count of its own. A prototype an object
// was made on before is given a layout of its own, and so is its chain
// (optimizeAsPrototype), as newOrdinary's second object on a prototype
// gives one: the first object made on a prototype keeps it in its table
// (newPolyObject), and a prototype used once -- a scope made on a fresh
// parent at each turn of a loop -- is given none.
func newCreated(proto *Object) *Object {
	if proto != nil && !polyable[struct{}](proto) {
		if proto.flags&objPolyProto != 0 || proto.shape != nil && !proto.shape.unique {
			optimizeAsPrototype(proto)
		}
		if root := rootFor(ClassObject, proto); root != nil && root.slack != 0 {
			return newShapedLiteral(root, ClassObject, min(int(root.slack), maxSlack))
		}
	}
	return newObject(proto, ClassObject)
}

// newObjectExt returns a bare object with side fields (ext), which every
// class but ClassObject has and an ordinary object only when it will carry
// internal slots.
func newObjectExt(proto *Object, class Class, flags objFlags) *Object {
	if class == ClassArray {
		x := &arrayExtObject{Object: Object{shape: rootFor(class, proto), class: class, flags: flags}}
		x.embedArrayExt(&x.side)
		return &x.Object
	}
	x := &extObject{Object: Object{shape: rootFor(class, proto), class: class, flags: flags}}
	x.embedExt(&x.side)
	return &x.Object
}

// arrayExtObject is extObject for an array.
type arrayExtObject struct {
	Object
	side arrayExt
}

// extObject is an object of a kind that always has an ext, with it in the
// same allocation.
type extObject struct {
	Object
	side objectExt
}

// literalObject is an ordinary object with room for its first few properties
// in the same allocation.
//
// An object literal says how many properties it is about to be given, and a
// parsed JSON object is the same shape: the table would otherwise be a second
// allocation for every one of them. The room is wasted on an object with fewer
// properties than this, which is the trade -- a few words against a trip to the
// allocator.
type literalObject struct {
	Object
	inline [3]Value
}

// literalObject1 and literalObject2 are literalObject for an object that says
// it will have one property or two. Each is the next size class down: a pair's
// two fields, the commonest of all, fit in 64 bytes rather than 80.
type literalObject1 struct {
	Object
	inline [1]Value
}

type literalObject2 struct {
	Object
	inline [2]Value
}

// wideLiteral stores a learned property table beside the header. The two
// arrays of Value have the same alignment and form one contiguous table.
type wideLiteral[A [4]Value | [8]Value | [12]Value] struct {
	_ [0]func()
	Object
	first [8]Value
	tail  A
}

func newWideInline[A [4]Value | [8]Value | [12]Value](s *shape, class Class, n int) *Object {
	lo := new(wideLiteral[A])
	lo.class, lo.flags, lo.valc = class, objExtensible|objInlineProps, uint32(n)
	lo.shape, lo.valp = s, &lo.first[0]
	return &lo.Object
}

// largeLiteralObject holds four to eight property slots beside the header.
type largeLiteralObject[A [4]Value | [5]Value | [6]Value | [7]Value | [8]Value] struct {
	Object
	inline A
}

func newLargeLiteralObject[A [4]Value | [5]Value | [6]Value | [7]Value | [8]Value](s *shape, class Class) *Object {
	lo := new(largeLiteralObject[A])
	lo.class, lo.flags, lo.valc = class, objExtensible|objInlineProps, uint32(len(lo.inline))
	lo.shape, lo.valp = s, &lo.inline[0]
	return &lo.Object
}

// recordBlockArrays are the rooms an object made with its record's room in
// its own allocation has (recordBlock): its names' room, then its record's,
// together a size class's, from 64 bytes to 1,280: one for each class of
// the object's header and a whole number of Values, so that no room takes
// a class past the one it fills.
type recordBlockArrays interface {
	[2]Value | [3]Value | [4]Value | [5]Value | [6]Value | [7]Value | [8]Value |
		[9]Value | [10]Value | [11]Value | [12]Value | [13]Value | [14]Value | [16]Value |
		[18]Value | [20]Value | [22]Value | [24]Value | [26]Value | [28]Value |
		[30]Value | [34]Value | [38]Value | [42]Value | [46]Value | [54]Value |
		[62]Value | [70]Value | [78]Value
}

// recordBlock is an ordinary object with room for n names' values and,
// after them, for the values of a record of its index keys of one word
// (ordelems_word.go): what is left of the size class past the names' room.
// Its first index store puts its record there, with no allocation; names
// that outgrow the room leave it, and the record stays.
type recordBlock[A recordBlockArrays] struct {
	_ [0]func()
	Object
	vals A
}

// maxBlockRoom is the most values recordBlockArrays has room for.
const maxBlockRoom = 78

// blockRoom is the room of the recordBlockArrays that room for n names, at
// most maxBlockRoom, takes, all of it for them.
func blockRoom(n int) int {
	switch {
	case n <= 14:
		return n
	case n <= 30:
		return (n + 1) &^ 1
	case n <= 46:
		return 30 + (n-30+3)&^3
	}
	return 46 + (n-46+7)&^7
}

func newRecordBlock[A recordBlockArrays](s *shape, class Class, n int) *Object {
	b := new(recordBlock[A])
	b.class, b.flags, b.valc = class, objExtensible|objInlineProps, uint32(n)
	b.recAt, b.recBlock = uint8(n), uint8(min(len(b.vals)-n, recordWordRoom))
	b.shape, b.valp = s, &b.vals[0]
	return &b.Object
}

// newShapedRecord is newShapedLiteral for an object of layout s that is
// about to be given n properties and rec index keys in a record of one
// word, rec learned where the object is made (siteObserve): one
// allocation holds both, as a size class past their room. Where there is
// no record, or they take more than the largest, it is newShapedLiteral's
// object, and the record is made apart at its first store. Room for more
// names than newShapedLiteral has an allocation for is one of these with no
// record (newWideLiteral).
func newShapedRecord(s *shape, class Class, n, rec int) *Object {
	if rec == 0 && n <= maxSlack || max(n, 1)+rec > maxBlockRoom {
		return newShapedLiteral(s, class, n)
	}
	n = max(n, 1)
	// The even rooms in the order they had before the odd ones, each odd one
	// asked for only within its even neighbor's case: an even need meets one
	// compare more below 16 values, past 38 and past 62, and none else.
	switch need := n + rec; {
	case need <= 2:
		return newRecordBlock[[2]Value](s, class, n)
	case need <= 4:
		if need == 3 {
			return newRecordBlock[[3]Value](s, class, n)
		}
		return newRecordBlock[[4]Value](s, class, n)
	case need <= 6:
		if need == 5 {
			return newRecordBlock[[5]Value](s, class, n)
		}
		return newRecordBlock[[6]Value](s, class, n)
	case need <= 8:
		if need == 7 {
			return newRecordBlock[[7]Value](s, class, n)
		}
		return newRecordBlock[[8]Value](s, class, n)
	case need <= 10:
		if need == 9 {
			return newRecordBlock[[9]Value](s, class, n)
		}
		return newRecordBlock[[10]Value](s, class, n)
	case need <= 12:
		if need == 11 {
			return newRecordBlock[[11]Value](s, class, n)
		}
		return newRecordBlock[[12]Value](s, class, n)
	case need <= 14:
		if need == 13 {
			return newRecordBlock[[13]Value](s, class, n)
		}
		return newRecordBlock[[14]Value](s, class, n)
	case need <= 16:
		return newRecordBlock[[16]Value](s, class, n)
	case need <= 18:
		return newRecordBlock[[18]Value](s, class, n)
	case need <= 20:
		return newRecordBlock[[20]Value](s, class, n)
	case need <= 22:
		return newRecordBlock[[22]Value](s, class, n)
	case need <= 24:
		return newRecordBlock[[24]Value](s, class, n)
	case need <= 26:
		return newRecordBlock[[26]Value](s, class, n)
	case need <= 28:
		return newRecordBlock[[28]Value](s, class, n)
	case need <= 30:
		return newRecordBlock[[30]Value](s, class, n)
	case need <= 34:
		return newRecordBlock[[34]Value](s, class, n)
	case need <= 38:
		return newRecordBlock[[38]Value](s, class, n)
	case need <= 46:
		if need <= 42 {
			return newRecordBlock[[42]Value](s, class, n)
		}
		return newRecordBlock[[46]Value](s, class, n)
	case need <= 54:
		return newRecordBlock[[54]Value](s, class, n)
	case need <= 62:
		return newRecordBlock[[62]Value](s, class, n)
	case need <= 70:
		return newRecordBlock[[70]Value](s, class, n)
	}
	return newRecordBlock[[78]Value](s, class, n)
}

// recordBlockAt is the room o's own allocation has for its record's
// values (recBlock), where it has any.
func (o *Object) recordBlockAt() unsafe.Pointer {
	return unsafe.Add(unsafe.Pointer(o), unsafe.Sizeof(Object{})+uintptr(o.recAt)*unsafe.Sizeof(Value{}))
}

// newLiteralObject returns an object that is about to be given n properties.
// One that says none -- a constructor that fills its object in elsewhere --
// gets the room for three.
func newLiteralObject(proto *Object, class Class, n int) *Object {
	return newShapedLiteral(rootFor(class, proto), class, n)
}

// newShapedLiteral is newLiteralObject for the layout s, which says the
// object's prototype: a literal's or a constructor's root (orRoot).
// Initialize each header in its allocation, keeping its pointer stores
// together so that they share a write-barrier check.
func newShapedLiteral(s *shape, class Class, n int) *Object {
	switch n {
	case 1:
		lo := new(literalObject1)
		lo.class, lo.flags, lo.valc = class, objExtensible|objInlineProps, uint32(len(lo.inline))
		lo.shape, lo.valp = s, &lo.inline[0]
		return &lo.Object
	case 2:
		lo := new(literalObject2)
		lo.class, lo.flags, lo.valc = class, objExtensible|objInlineProps, uint32(len(lo.inline))
		lo.shape, lo.valp = s, &lo.inline[0]
		return &lo.Object
	case 4:
		return newLargeLiteralObject[[4]Value](s, class)
	case 5:
		return newLargeLiteralObject[[5]Value](s, class)
	case 6:
		return newLargeLiteralObject[[6]Value](s, class)
	case 7:
		return newLargeLiteralObject[[7]Value](s, class)
	case 8:
		return newLargeLiteralObject[[8]Value](s, class)
	}
	if n > len(literalObject{}.inline) {
		return newWideLiteral(s, class, n)
	}
	lo := new(literalObject)
	lo.class, lo.flags, lo.valc = class, objExtensible|objInlineProps, uint32(len(lo.inline))
	lo.shape, lo.valp = s, &lo.inline[0]
	return &lo.Object
}

// newRoomyObject is newShapedLiteral for an object whose n is room it may
// come to need, not what its maker fills: a construction's, a pool's. Where
// n takes a table of its own and code relies on the layout's objects having
// their values in them, it is made with the most room that fits in it: what
// fills a pool for native code, or constructs for it, makes no frame, and
// may not break the code that asked. An object that outgrows it is given
// its table by what adds the property, which asks (jitAddApart), of the
// layout it comes to then.
func newRoomyObject(s *shape, class Class, n int) *Object {
	if n > maxBlockRoom && jitApartBreaks(s) {
		n = maxBlockRoom
	}
	return newShapedLiteral(s, class, n)
}

// newRoomyRecord is newShapedRecord for such an object.
func newRoomyRecord(s *shape, class Class, n, rec int) *Object {
	if max(n, 1)+rec > maxBlockRoom {
		return newRoomyObject(s, class, n)
	}
	return newShapedRecord(s, class, n, rec)
}

// newWideLiteral is newShapedLiteral for more than eight properties: an
// object with room for them in its own allocation, up to maxBlockRoom, and
// past that a table of its own. An object of an empty literal's site has the
// room the site learned, no more; any other all its allocation has.
func newWideLiteral(s *shape, class Class, n int) *Object {
	if s != nil && s.rootClass == emptyRootClass && n <= 20 {
		switch {
		case n <= 12:
			return newWideInline[[4]Value](s, class, n)
		case n <= 16:
			return newWideInline[[8]Value](s, class, n)
		default:
			return newWideInline[[12]Value](s, class, n)
		}
	}
	if n <= maxBlockRoom {
		if s == nil || s.rootClass != emptyRootClass {
			n = blockRoom(n)
		}
		return newShapedRecord(s, class, n, 0)
	}

	o := &Object{shape: s, class: class, flags: objExtensible}
	o.setVals(make([]Value, 0, n))
	if s != nil {
		o.noteApart(apartMade)
	}
	return o
}

// newLiteralPair makes an ordinary object of shape s with its two values.
// Keep the header and value pointers together so that their initialization
// shares one write-barrier check.
func newLiteralPair(s *shape, first, second Value) *Object {
	lo := new(literalObject2)
	lo.flags, lo.valn, lo.valc = objExtensible|objInlineProps, 2, 2
	lo.inline[0].num, lo.inline[1].num = first.num, second.num
	lo.shape, lo.valp, lo.inline[0].ref, lo.inline[1].ref = s, &lo.inline[0], first.ref, second.ref
	return &lo.Object
}

// objectPair is the JSON parser's objectOf of an object it has every key
// of, a pair -- two values, no room -- made with its values in place
// (newLiteralPair). It is here, not among the parser's functions, so that
// objectOf keeps its size and the parser's code after it its layout.
func (p *jsonParser) objectPair(s *shape, mark int) *Object {
	vals := p.scratch[mark:]
	if len(vals) != 2 {
		return p.objectOf(s, mark, 0)
	}
	o := newLiteralPair(s, vals[0], vals[1])
	clear(vals)
	p.scratch = p.scratch[:mark]
	if verifyShapes {
		checkShape(o)
	}
	return o
}

// errorObject carries the Go wrapper used to propagate this error through the
// interpreter. An Error and its wrapper have the same lifetime, so keeping
// them together avoids a second allocation each time the Error is thrown.
type errorObject struct {
	Object
	side    objectExt
	inline  [3]Value
	thrown  Thrown
	details errorDetails
}

func newErrorObject(proto *Object) *Object {
	eo := &errorObject{
		Object: Object{shape: rootFor(ClassError, proto), class: ClassError, flags: objExtensible | objInlineProps},
	}
	eo.setRoom(&eo.inline[0], len(eo.inline))
	eo.embedExt(&eo.side)
	eo.thrown.errorDetails = &eo.details
	eo.side.data = &eo.thrown
	return &eo.Object
}

// arrayObject is an array with room for its first few elements in the same
// allocation, which is what an array literal and a small result array need.
//
// Four is what the literals a program writes mostly hold; newArrayStorage
// has larger rooms, up to sixteen, and a longer one gets storage of its
// own, sized exactly.
type arrayObject struct {
	Object
	side   arrayExt
	inline [4]Value
}

// newArrayObject returns an array about to be given n elements.
func newArrayObject(proto *Object, n int) *Object {
	o, elems := newArrayStorage(n)
	if o == nil {
		o = newObject(proto, ClassArray)
		o.extAt().elems = make([]Value, n)
		return o
	}
	o.shape, o.class, o.flags = rootFor(ClassArray, proto), ClassArray, objExtensible|objArrayLengthWritable|objHasExt
	o.extAt().elems = elems[:n]
	return o
}

// newArrayStorage makes an Object with room for n elements in the same
// allocation, and returns the room, or nil for an n too large for one. Each
// room is sized so that the whole fills one of Go's size classes on a
// 64-bit platform: an array literal of up to sixteen elements, or a small
// result array, is one allocation rather than two, in about the space two
// took.
func newArrayStorage(n int) (*Object, []Value) {
	switch {
	case n <= len(arrayObject{}.inline):
		ao := new(arrayObject)
		ao.embedArrayExt(&ao.side)
		return &ao.Object, ao.inline[:]
	case n <= 6:
		x := new(struct {
			Object
			side   arrayExt
			inline [6]Value
		})
		x.embedArrayExt(&x.side)
		return &x.Object, x.inline[:]
	case n <= 8:
		x := new(struct {
			Object
			side   arrayExt
			inline [8]Value
		})
		x.embedArrayExt(&x.side)
		return &x.Object, x.inline[:]
	case n <= 10:
		x := new(struct {
			Object
			side   arrayExt
			inline [10]Value
		})
		x.embedArrayExt(&x.side)
		return &x.Object, x.inline[:]
	case n <= 12:
		x := new(struct {
			Object
			side   arrayExt
			inline [12]Value
		})
		x.embedArrayExt(&x.side)
		return &x.Object, x.inline[:]
	case n <= 16:
		x := new(struct {
			Object
			side   arrayExt
			inline [16]Value
		})
		x.embedArrayExt(&x.side)
		return &x.Object, x.inline[:]
	}
	return nil, nil
}

// matchResultObject is the array a regular expression's match gives, with
// room in the same allocation for its index, input, groups and indices, for
// its first few elements, and for the string of what matched: a program that
// matches in a loop makes one each time round, and the matched text is the
// one element every match has. It is the array of a match the d flag asked
// for; the others' are sized to their elements (matchResult1Object and the
// rest).
type matchResultObject struct {
	Object
	side   arrayExt
	fields [4]Value
	inline [4]Value
	str    String
}

// matchResult1Object is matchResultObject for the commonest match, of a
// pattern with no groups and no d flag: one element, and index, input and
// groups.
type matchResult1Object struct {
	Object
	side   arrayExt
	fields [3]Value
	inline [1]Value
	str    String
}

// matchResult2Object, matchResult3Object and matchResult4Object are
// matchResult1Object for a pattern of one, two and three groups: room for
// each element and nothing else, which makes each the size class it fills,
// 208, 224 and 240 bytes -- a matchResultObject is 256.
type matchResult2Object struct {
	Object
	side   arrayExt
	fields [3]Value
	inline [2]Value
	str    String
}

type matchResult3Object struct {
	Object
	side   arrayExt
	fields [3]Value
	inline [3]Value
	str    String
}

type matchResult4Object struct {
	Object
	side   arrayExt
	fields [3]Value
	inline [4]Value
	str    String
}

// matchResultNObject is the array of a match of more groups, without the
// d flag, whose elements are a slice of their own.
type matchResultNObject struct {
	Object
	side   arrayExt
	fields [3]Value
	str    String
}

// newMatchResult returns a match's array, about to be given n elements, and
// room for the string of its first. indices says whether it will have the
// d flag's indices too.
func newMatchResult(proto *Object, n int, indices bool) (*Object, *String) {
	o := Object{
		shape: rootFor(ClassArray, proto), class: ClassArray,
		flags: objExtensible | objArrayLengthWritable | objInlineProps,
	}
	if !indices {
		switch n {
		case 1:
			mo := &matchResult1Object{Object: o}
			mo.setRoom(&mo.fields[0], len(mo.fields))
			mo.embedArrayExt(&mo.side)
			mo.side.elems = mo.inline[:]
			return &mo.Object, &mo.str
		case 2:
			mo := &matchResult2Object{Object: o}
			mo.setRoom(&mo.fields[0], len(mo.fields))
			mo.embedArrayExt(&mo.side)
			mo.side.elems = mo.inline[:]
			return &mo.Object, &mo.str
		case 3:
			mo := &matchResult3Object{Object: o}
			mo.setRoom(&mo.fields[0], len(mo.fields))
			mo.embedArrayExt(&mo.side)
			mo.side.elems = mo.inline[:]
			return &mo.Object, &mo.str
		case 4:
			mo := &matchResult4Object{Object: o}
			mo.setRoom(&mo.fields[0], len(mo.fields))
			mo.embedArrayExt(&mo.side)
			mo.side.elems = mo.inline[:]
			return &mo.Object, &mo.str
		}
		mo := &matchResultNObject{Object: o}
		mo.setRoom(&mo.fields[0], len(mo.fields))
		mo.embedArrayExt(&mo.side)
		mo.side.elems = make([]Value, n)
		return &mo.Object, &mo.str
	}
	mo := &matchResultObject{Object: o}
	mo.setRoom(&mo.fields[0], len(mo.fields))
	mo.embedArrayExt(&mo.side)
	if n <= len(mo.inline) {
		mo.side.elems = mo.inline[:n]
	} else {
		mo.side.elems = make([]Value, n)
	}
	return &mo.Object, &mo.str
}

// funcObject is an object that is also a function.
//
// The two parts are allocated together: a callable object always needs both,
// and a closure created in a loop is common enough that the second allocation
// showed up in the profile.
type funcObject struct {
	Object
	side objectExt
	fn   funcData
}

// newFuncObject creates a callable object and returns its function data, which
// the caller fills in.
func newFuncObject(proto *Object, class Class) (*Object, *funcData) {
	fo := &funcObject{Object: Object{shape: rootFor(class, proto), class: class, flags: objExtensible}}
	fo.embedExt(&fo.side)
	fo.side.data = &fo.fn
	return &fo.Object, &fo.fn
}

// funcSlabSize is how many function objects are allocated at a time for the
// built-ins.
//
// A realm has hundreds of them and they all live as long as it does, so they
// are cut from a slab rather than allocated one by one. Nothing else may be
// allocated this way: an object that outlives its neighbours would keep the
// whole slab alive.
const funcSlabSize = 64

// newSlabFuncObject creates a callable object from the runtime's slab, while
// there is one: a function made after the realm is built -- a module's export
// getter, the continuation of an await -- is allocated on its own, since it may
// not outlive its neighbours holding them all alive.
func (r *Runtime) newSlabFuncObject(proto *Object, class Class) (*Object, *funcData) {
	if len(r.funcSlab) == 0 {
		if !r.building {
			return newFuncObject(proto, class)
		}
		r.funcSlab = make([]funcObject, funcSlabSize)
	}
	fo := &r.funcSlab[0]
	r.funcSlab = r.funcSlab[1:]
	fo.Object = Object{shape: rootFor(class, proto), class: class, flags: objExtensible}
	fo.embedExt(&fo.side)
	fo.side.data = &fo.fn
	return &fo.Object, &fo.fn
}

// scriptFuncObject is a function with a body of its own, which needs a closure
// that says what it captured. Small variants below carry the capture slots in
// the same allocation without making every function pay for the largest one.
type scriptFuncObject struct {
	funcObject
	cl closure
}

type scriptFuncObject1 struct {
	scriptFuncObject
	captured [1]*upvalue
}

type scriptFuncObject2 struct {
	scriptFuncObject
	captured [2]*upvalue
}

type scriptFuncObject3 struct {
	scriptFuncObject
	captured [3]*upvalue
}

type scriptFuncObject4 struct {
	scriptFuncObject
	captured [4]*upvalue
}

// The larger variants fill successive allocation size classes. A capture
// list has the function object's lifetime, so it need not be allocated apart.
type scriptFuncObject5 struct {
	scriptFuncObject
	captured [5]*upvalue
}

type scriptFuncObject9 struct {
	scriptFuncObject
	captured [9]*upvalue
}

type scriptFuncObject13 struct {
	scriptFuncObject
	captured [13]*upvalue
}

type scriptFuncObject17 struct {
	scriptFuncObject
	captured [17]*upvalue
}

// arrowFuncObject is scriptFuncObject for an arrow, with the surroundings it
// captures, which every arrow has, in the same allocation.
type arrowFuncObject struct {
	scriptFuncObject
	extra funcExtra
}

type arrowFuncObject1 struct {
	arrowFuncObject
	captured [1]*upvalue
}

type arrowFuncObject2 struct {
	arrowFuncObject
	captured [2]*upvalue
}

// newScriptFuncObject creates a callable object together with the closure and
// the upvalue slots that go with it, and, for an arrow, its funcExtra.
func newScriptFuncObject(proto *Object, class Class, upvalues int, arrow bool) (*Object, *funcData, *closure, []*upvalue, *funcExtra) {
	var fo *scriptFuncObject
	var captured []*upvalue
	var extra *funcExtra
	switch {
	case arrow && upvalues == 0:
		x := &arrowFuncObject{}
		fo, extra = &x.scriptFuncObject, &x.extra
	case arrow && upvalues == 1:
		x := &arrowFuncObject1{}
		fo, extra, captured = &x.scriptFuncObject, &x.extra, x.captured[:]
	case arrow && upvalues == 2:
		x := &arrowFuncObject2{}
		fo, extra, captured = &x.scriptFuncObject, &x.extra, x.captured[:]
	case arrow:
		extra = &funcExtra{}
	}
	if fo != nil {
		upvalues = -1
	}
	switch upvalues {
	case -1:
	case 0:
		fo = &scriptFuncObject{}
	case 1:
		x := &scriptFuncObject1{}
		fo, captured = &x.scriptFuncObject, x.captured[:]
	case 2:
		x := &scriptFuncObject2{}
		fo, captured = &x.scriptFuncObject, x.captured[:]
	case 3:
		x := &scriptFuncObject3{}
		fo, captured = &x.scriptFuncObject, x.captured[:]
	case 4:
		x := &scriptFuncObject4{}
		fo, captured = &x.scriptFuncObject, x.captured[:]
	case 5:
		x := &scriptFuncObject5{}
		fo, captured = &x.scriptFuncObject, x.captured[:]
	case 6, 7, 8, 9:
		x := &scriptFuncObject9{}
		fo, captured = &x.scriptFuncObject, x.captured[:upvalues:upvalues]
	case 10, 11, 12, 13:
		x := &scriptFuncObject13{}
		fo, captured = &x.scriptFuncObject, x.captured[:upvalues:upvalues]
	case 14, 15, 16, 17:
		x := &scriptFuncObject17{}
		fo, captured = &x.scriptFuncObject, x.captured[:upvalues:upvalues]
	default:
		fo = &scriptFuncObject{}
		captured = make([]*upvalue, upvalues)
	}
	// Every variant is freshly allocated; its empty property storage is
	// already zero, including while the collector marks.
	fo.shape, fo.class, fo.flags = rootFor(class, proto), class, objExtensible
	fo.embedExt(&fo.side)
	fo.side.data = &fo.fn
	return &fo.Object, &fo.fn, &fo.cl, captured, extra
}

// Class returns the object's class.
func (o *Object) Class() Class { return o.class }

// Proto returns the object's prototype, which may be nil.
func (o *Object) Proto() *Object { return o.proto() }

// IsExtensible reports whether new properties may be added.
func (o *Object) IsExtensible() bool { return o.flags&objExtensible != 0 }

// MarkHTMLDDA gives the object Annex B's [[IsHTMLDDA]] slot. It is for an
// object being made, before any script has seen it: typeof an object does not
// change over its life.
func (o *Object) MarkHTMLDDA() { o.flags |= objHTMLDDA }

// IsCallable reports whether the object can be called.
func (o *Object) IsCallable() bool {
	if _, ok := o.dataOf().(*funcData); ok {
		return true
	}
	// A proxy is callable exactly when its target is, which is what makes the
	// apply and construct traps reachable.
	if p, ok := o.dataOf().(*proxyData); ok {
		return p.callable
	}
	return false
}

// IsArray reports whether the object is an ordinary array.
// isArray answers the same question as IsArray but reports a revoked proxy,
// which has no target left to ask and so cannot be classified at all.
func (r *Runtime) isArray(v Value) (bool, error) {
	if !v.IsObject() {
		return false, nil
	}
	o := v.Object()
	for {
		if o.class == ClassArray {
			return true, nil
		}
		p := proxyOf(o)
		if p == nil {
			return false, nil
		}
		if p.revoked {
			return false, r.throwTypeError("cannot perform an operation on a revoked proxy")
		}
		o = p.target
	}
}

func (o *Object) IsArray() bool {
	// A proxy is an array exactly when its target is, all the way down: what
	// Array.isArray and JSON.stringify both need to decide is whether the thing
	// behaves like an array, not what kind of object it literally is.
	for {
		if o.class == ClassArray {
			return true
		}
		p := proxyOf(o)
		if p == nil {
			return false
		}
		o = p.target
	}
}

// ---------------------------------------------------------------------------
// Own property access
// ---------------------------------------------------------------------------

// propIndex is the lookup table of an object with many properties.
type propIndex struct {
	slots slotTable
	// recent caches lookups in slots, by the key's low bits. The same few keys
	// are asked for over and over -- the globals a loop reads and writes, the
	// methods of a prototype, the setters an assignment looks for up the chain
	// -- and hashing each time is most of what finding them costs.
	//
	// An entry is a key and where it is, or -1 for a key the object does not
	// have. Where a key is is checked against the table on every use, so a
	// delete or a move makes an entry miss rather than lie; and a key being
	// added overwrites its entry, so that it is never found missing.
	recent [16]recentKey
	// indexKeys is set once a key that is an array index has been added,
	// and stays set: that the table has none is then certain when it is
	// clear.
	indexKeys bool
}

type recentKey struct {
	key Atom
	idx int32
}

func newPropIndex(n int) *propIndex {
	x := &propIndex{}
	x.slots.init(n)
	return x
}

// slotTable is an index's keys and their slots: a table of open addressing,
// probed in turn from the key's hash. A Go map of the same, hashing each key
// with AES and probing its groups, had been three quarters of the time a
// lookup of a dictionary's key took -- a symbol table's, which Typescript's
// compiler keeps in objects.
type slotTable struct {
	e []slotEntry
	// n is the keys it holds, used the entries a key has had, deleted
	// ones included, which stay in the probe.
	n, used int
}

// slotEntry is a key and its slot, or slotEmpty or slotDeleted.
type slotEntry struct {
	key Atom
	idx int32
}

const (
	slotEmpty   = -2
	slotDeleted = -1
)

func (t *slotTable) init(n int) {
	size := 8
	for size < 2*n {
		size *= 2
	}
	t.e = make([]slotEntry, size)
	for i := range t.e {
		t.e[i].idx = slotEmpty
	}
	t.n, t.used = 0, 0
}

func (t *slotTable) home(key Atom) int {
	return int((uint32(key) * slotHomeMul) >> slotHomeShift)
}

// slotHomeMul and slotHomeShift make a key's first entry in a slotTable,
// before the table's mask: what the native handlers' probe of an index
// computes as home does (nativegen's indexFind).
const (
	slotHomeMul   = 0x9e3779b1
	slotHomeShift = 7
)

// get is key's slot.
func (t *slotTable) get(key Atom) (int32, bool) {
	mask := len(t.e) - 1
	for i := t.home(key) & mask; ; i = (i + 1) & mask {
		e := &t.e[i]
		if e.idx == slotEmpty {
			return 0, false
		}
		if e.key == key {
			return e.idx, e.idx >= 0
		}
	}
}

// set records key's slot.
func (t *slotTable) set(key Atom, idx int32) {
	if 2*(t.used+1) > len(t.e) {
		t.grow()
	}
	mask := len(t.e) - 1
	for i := t.home(key) & mask; ; i = (i + 1) & mask {
		e := &t.e[i]
		if e.idx == slotEmpty {
			*e = slotEntry{key, idx}
			t.n++
			t.used++
			return
		}
		if e.key == key {
			if e.idx < 0 {
				t.n++
			}
			e.idx = idx
			return
		}
	}
}

// del forgets key.
func (t *slotTable) del(key Atom) {
	mask := len(t.e) - 1
	for i := t.home(key) & mask; ; i = (i + 1) & mask {
		e := &t.e[i]
		if e.idx == slotEmpty {
			return
		}
		if e.key == key {
			if e.idx >= 0 {
				e.idx = slotDeleted
				t.n--
			}
			return
		}
	}
}

// grow makes room, leaving deleted keys behind.
func (t *slotTable) grow() {
	old := t.e
	t.init(t.n + 1)
	for _, e := range old {
		if e.idx >= 0 {
			t.set(e.key, e.idx)
		}
	}
}

// all calls f with each key and its slot.
func (t *slotTable) all(f func(Atom, int32)) {
	for _, e := range t.e {
		if e.idx >= 0 {
			f(e.key, e.idx)
		}
	}
}

// add records a key's slot.
func (x *propIndex) add(key Atom, i int32) {
	x.slots.set(key, i)
	x.recent[key&15] = recentKey{key, i}
	if key.IsIndex() || key == atomElemsSlot {
		// A record of index keys (ordelems.go) is index keys to what asks
		// the index, native code among them.
		x.indexKeys = true
	}
}

// noIndexKeys reports whether the object's table certainly has no key that is
// an array index short enough for an atom to carry, which a large table's
// index knows and a small one is scanned for, nor a record of such keys
// (objElemRecord), whose key the index counts as one (propIndex.add).
func (o *Object) noIndexKeys() bool {
	return o.flags&objElemRecord == 0 && o.noTableIndexKeys()
}

// noTableIndexKeys is noIndexKeys where the object is known to have no
// record.
func (o *Object) noTableIndexKeys() bool {
	if x := o.shapeIndex(); x != nil {
		return !x.indexKeys
	}
	for _, k := range o.keys() {
		if k.key.IsIndex() {
			return false
		}
	}
	return true
}

// keys is the keys and attributes of the object's properties, by position:
// its shape's, as many as it has values.
func (o *Object) keys() []propKey {
	if o.valn == 0 {
		return nil
	}
	return o.shape.keys[:int(o.valn)]
}

// propAt is the property at position i of the table.
func (o *Object) propAt(i int32) Property {
	k := o.shape.keys[i]
	return Property{key: k.key, flags: k.flags, value: o.vals()[i]}
}

// setFlagsAt changes the attributes of the property at position i, and so
// the object's layout.
func (o *Object) setFlagsAt(i int32, flags propFlags) {
	// What its callers change in place next -- the value (setOwnRaw), an
	// accessor's pair (defineAccessor) -- its layout does not show.
	o.redefined(i)
	if o.shape.keys[i].flags == flags {
		return
	}
	if t := o.shape.reconfigured(i, flags); t != nil {
		o.shape = t
		o.noteApart(apartMoved)
		if t.index == nil && int(o.valn) > linearScanLimit {
			o.buildIndex()
		}
		if verifyShapes {
			checkShape(o)
		}
		return
	}
	o.layoutChanged()
	o.shape.keys[i].flags = flags
}

// findOwn returns the position of an own property in the table, or -1.
func (o *Object) findOwn(key Atom) int32 {
	if x := o.shapeIndex(); x != nil {
		keys := o.keys()
		c := &x.recent[key&15]
		if c.key == key {
			// What the index says, or said before the key was deleted: a
			// position past the table is one of the layout's that the
			// object has not reached -- an index along a transition chain
			// is the chain's -- so the key is not the object's. Each object
			// built along a chain asked for its next key had found it
			// there, and so asked the map.
			if c.idx < 0 || int(c.idx) >= len(keys) {
				return -1
			}
			if k := keys[c.idx]; k.key == key && k.flags&propDeleted == 0 {
				return c.idx
			}
		}
		i, ok := x.slots.get(key)
		if !ok {
			i = -1
		}
		// What the index says is remembered, whatever this table holds there:
		// a borrowed index is shared with the layout's objects.
		c.key, c.idx = key, i
		if i >= 0 && (int(i) >= len(keys) || keys[i].key != key || keys[i].flags&propDeleted != 0) {
			// A key the object deleted, which the index it borrows has.
			return -1
		}
		return i
	}
	for i, k := range o.keys() {
		if k.key == key && k.flags&propDeleted == 0 {
			return int32(i)
		}
	}
	return -1
}

// buildIndex populates the lookup map once an object has enough properties for
// it to pay off. The index is the shape's.
func (o *Object) buildIndex() {
	x := newPropIndex(int(o.valn) * 2)
	for i, k := range o.keys() {
		if k.flags&propDeleted == 0 {
			x.add(k.key, int32(i))
		}
	}
	o.shape.index = x
	o.shape.borrowed = false
}

// getOwn returns an own property, excluding dense elements.
//
// It sees private members, so it is the lookup the private accessors use.
// Every path reachable from source goes through getOwnVisible instead.
func (o *Object) getOwn(key Atom) ownProp {
	return ownProp{o, o.findOwn(key)}
}

// getOwnVisible returns an own property that source can observe, which excludes
// private class members.
func (o *Object) getOwnVisible(key Atom) ownProp {
	p := o.getOwn(key)
	if p.ok() && p.flags()&propPrivate != 0 {
		p.i = -1
	}
	return p
}

// reserveProps makes room for n properties in all, so that an object built
// all at once grows its table once rather than at every doubling -- whether
// or not it has a table yet: a constructor is given its prototype before its
// methods, and an object spread into one is given all its keys. A table in
// the object's own allocation too small for them leaves it, as
// leaveInlineProps does.
func (o *Object) reserveProps(n int) {
	if int(o.valc) >= n {
		return
	}
	o.reserveTable(n)
	if o.shape != nil {
		o.noteApart(apartReserved)
	}
}

// reserveTable is reserveProps for an object given another layout before
// anything else sees it, by a caller that notes that layout's object apart
// (noteApart): the one it has, most often the root of every object made as
// it was, is not marked for it.
func (o *Object) reserveTable(n int) {
	if int(o.valc) >= n {
		return
	}
	vals := make([]Value, int(o.valn), n)
	copy(vals, o.vals())
	if o.flags&objInlineProps != 0 {
		o.shape.noteGrowth(n)
		clear(o.vals()[:int(o.valc)])
		o.flags &^= objInlineProps
	}
	o.setVals(vals)
}

// setOwnRaw installs a property, replacing any existing one, without consulting
// the prototype chain or any setter. An ordinary object's plain index goes
// to its record, and one given other attributes leaves it (setOwnRecord).
func (o *Object) setOwnRaw(key Atom, value Value, flags propFlags) {
	if key.IsIndex() && recordable(o) && o.setOwnRecord(key.Index(), value, flags) {
		return
	}
	if i := o.findOwn(key); i >= 0 {
		o.setFlagsAt(i, flags)
		o.vals()[i] = value
		return
	}
	if o.class == ClassArray && key.IsIndex() {
		// An element in the property table is what the sparse mark means. It is
		// set here, where such an element is created, so that nothing looks for
		// this index in dense storage afterwards and finds a second answer.
		o.markSparse()
	}
	if key == atomLength && o.class == ClassTypedArray {
		// Here, where every way to give it one comes: no layout holds a
		// typed array's properties for a cache or native code to add one.
		ownLengthAdded(o)
	}
	o.appendProp(Property{key: key, flags: flags, value: value})
}

// prependProps inserts properties ahead of every existing one.
//
// Only a function's synthesized length and name need this, and only once per
// function, so the shift and the index rebuild are not worth avoiding. Only a
// function's table may be shifted: a global name's site keeps the slot its
// name was found at for good, which holds that name or a tombstone only
// while no table that is an environment is ever shifted (see propCache).
func (o *Object) prependProps(ps []Property) {
	if o.fn() == nil {
		panic("prependProps on an object that is no function")
	}
	if len(ps) == 0 {
		return
	}
	for i := len(ps) - 1; i >= 0; i-- {
		o.insertProp(0, ps[i])
	}
}

// leaveInlineProps moves the properties out of the room the object carries
// for them, with room past them for more of them, and clears the room.
func (o *Object) leaveInlineProps(more int) {
	// Its constructor's next objects are given the room this one needed.
	o.shape.noteGrowth(int(o.valn) + more)
	old := o.vals()[:int(o.valc)]
	vals := make([]Value, int(o.valn), 2*int(o.valc)+more)
	copy(vals, o.vals())
	o.setVals(vals)
	clear(old)
	o.flags &^= objInlineProps
}

// insertProp puts a property at a given position rather than at the end, which
// a property created later than it would have been needs: where a key sits in
// the table is where an ownKeys walk reports it. As with prependProps, only a
// function's table may be shifted.
func (o *Object) insertProp(at int, p Property) {
	if o.fn() == nil {
		panic("insertProp on an object that is no function")
	}
	if at >= int(o.valn) {
		o.appendProp(p)
		return
	}
	o.layoutChanged()
	if o.flags&objInlineProps != 0 && int(o.valn) == int(o.valc) {
		o.leaveInlineProps(1)
	}
	s := o.shape
	o.setVals(slices.Insert(o.vals(), at, p.value))
	s.keys = slices.Insert(s.keys[:s.n], at, propKey{p.key, p.flags})
	s.n = int32(o.valn)
	if o.shapeIndex() != nil || int(o.valn) > linearScanLimit {
		o.buildIndex()
	}
}

func (o *Object) appendProp(p Property) {
	if int(o.valn) == int(o.valc) {
		o.outgrowProps()
	}
	o.putVal(p.value)
	o.shapeAdded(propKey{p.key, p.flags})
}

// putVal appends v to the object's property values, which have room for it
// (outgrowProps): a store and a count. It is appendVal without the call to
// grow the table, which kept that one from being inlined (a cost of 88)
// into appendProp and appendTransition, where it was a call for every
// property an object is given.
func (o *Object) putVal(v Value) {
	n := o.valn
	*(*Value)(unsafe.Add(unsafe.Pointer(o.valp), uintptr(n)*unsafe.Sizeof(Value{}))) = v
	o.valn = n + 1
}

// outgrowProps is called as the object's table, full, is given one more
// property, and leaves it room for it. Properties in the room its
// allocation carries leave it (leaveInlineProps); a table of its own is
// grown as an append would grow it. The root of its layout notes the room
// its objects come to need (growRoom), so that the next are made with it
// (tbuilder's OpNewObject, roomFor), as V8's slack tracking sizes a
// constructor's objects by what its first ones came to have: this object's
// properties and the one it is given, or, if more, what the objects before
// it came to along the transitions it is following, the first out of each
// layout (firstTransition), held or weak -- a sweep makes them weak, which
// had made the room depend on when it ran. An object literal's objects
// given twenty properties had each been made with room for nine, then
// grown to eighteen and to thirty-six.
//
// Not for a keyed store's object, which, past the soft limit, is a
// dictionary (shapeAdded), and whose root's room says how many keys the
// store adds before then: taught by each object of a site used as a table
// of names, it would have let each go further than the last.
func (o *Object) outgrowProps() {
	if o.flags&objInlineProps != 0 {
		o.leaveInlineProps(1)
	} else {
		o.setVals(slices.Grow(o.vals(), 1))
	}
	s := o.shape
	if s == nil || s.unique || s.loose || s.tree.keyed == o {
		return
	}
	root := s.root()
	limit := root.roomLimit()
	if int(root.slack) >= limit {
		return
	}
	n := int(o.valn) + 1
	for c := s.firstTransition(); c != nil && n < limit; c = c.firstTransition() {
		n = int(c.n)
	}
	root.growRoom(n)
}

// deleteOwn removes an own property, reporting whether it existed and was
// configurable.
func (o *Object) deleteOwn(key Atom) bool {
	i := o.findOwn(key)
	if i < 0 {
		return true // deleting an absent property succeeds
	}
	if o.shape.keys[i].flags&propConfigurable == 0 {
		return false
	}
	if s := o.shape; !s.unique && !s.loose && s.parent != nil && i == s.n-1 &&
		(o.class != ClassFunction || key != atomName && key != atomLength) {
		// Not a function without its name or length: the functions that
		// still answer those themselves have the layout it would go back to
		// (synthesizes).
		o.dropLast()
		return true
	}
	o.tombstone(i)
	return true
}

// dropLast deletes the key last added to o's layout, a shared one that is
// no root: o goes back to the layout it had before, as V8 rolls a map back
// along its transition, rather than to one of its own.
func (o *Object) dropLast() {
	s := o.shape
	i := s.n - 1
	o.vals()[i] = Value{}
	o.setVals(o.vals()[:i])
	o.shape = s.parent
	o.noteApart(apartMoved)
	if verifyShapes {
		checkShape(o)
	}
}

// tombstone deletes the property at position i of the table, leaving a
// tombstone rather than splicing it out, so that the remaining positions stay
// valid.
func (o *Object) tombstone(i int32) {
	key := o.shape.keys[i].key
	if jitBuilt && o.flags&objGlobalBindings != 0 {
		globalDeleted(o, i)
	}
	o.layoutChanged()
	o.shape.keys[i] = propKey{key: atomEmpty, flags: propDeleted}
	o.vals()[i] = Value{}
	if x := o.shapeIndex(); x != nil && !o.shape.borrowed {
		x.slots.del(key)
	}
}

// ownKeys returns the object's own property keys in specification order:
// integer indices in ascending numeric order, then string keys in insertion
// order, then symbol keys in insertion order.
func (o *Object) ownKeys(includeSymbols bool, atoms *atomTable) []Atom {
	keys := make([]Atom, 0, len(o.elemsOf())+int(o.valn)+2)

	// A typed array's elements are backed by a buffer rather than by the
	// property table, but they are own properties and must be listed.
	if o.class == ClassTypedArray {
		if t, ok := o.dataOf().(*typedArrayData); ok {
			for i := 0; i < t.count(); i++ {
				keys = append(keys, atoms.indexAtom(uint32(i)))
			}
		}
	}

	// A String object's characters are own properties too, indexed and
	// enumerable, which is what makes Object.keys(new String("ab")) list them.
	// Its length is one as well, synthesized on demand like a function's.
	if o.class == ClassStringWrapper {
		if s, ok := o.dataOf().(*String); ok {
			for i := 0; i < s.Len(); i++ {
				keys = append(keys, atoms.indexAtom(uint32(i)))
			}
		}
	}

	// Dense elements are already in ascending index order.
	dense := len(keys)
	for i, v := range o.elemsOf() {
		if v.ref == nil && v.IsUninitialized() {
			// A hole in a dense array is not an own property.
			continue
		}
		keys = append(keys, atoms.indexAtom(uint32(i)))
	}
	// An ordinary object's record's, in order too (ordelems.go).
	if o.hasRecord() {
		for _, i := range o.recIndices(nil) {
			keys = append(keys, Atom(atomIndexTag|i))
		}
	}

	// Index-valued keys stored in the property table must be merged in
	// ascending order ahead of the string keys. The largest indices are
	// spelled out rather than carried in the atom, and they belong with the
	// rest.
	var indexKeys []indexedAtom
	for _, p := range o.keys() {
		if p.flags&propDeleted != 0 {
			continue
		}
		if ix, ok := atoms.arrayIndex(p.key); ok {
			indexKeys = append(indexKeys, indexedAtom{p.key, ix})
		}
	}
	if len(indexKeys) > 0 {
		// They go among the dense elements, not after them: an element
		// given attributes or an accessor moves to the table, and is still
		// where its index puts it.
		sortIndexedAtoms(indexKeys)
		elems := append([]Atom(nil), keys[dense:]...)
		keys = keys[:dense]
		i := 0
		for _, k := range indexKeys {
			for i < len(elems) && elems[i].Index() < k.index {
				keys = append(keys, elems[i])
				i++
			}
			keys = append(keys, k.atom)
		}
		keys = append(keys, elems[i:]...)
	}

	// An array's length is synthesized rather than stored, but it is an own
	// property, and it was the first one the array had -- so it comes after the
	// indices, which always come first, and before every other string key. A
	// string object's length is in the same position, after any index a script
	// added past the end of the string.
	if o.class == ClassArray {
		keys = append(keys, atomLength)
	}
	if o.class == ClassStringWrapper && !o.getOwn(atomLength).ok() {
		if _, ok := o.dataOf().(*String); ok {
			keys = append(keys, atomLength)
		}
	}

	// A function's length and name are synthesized on demand, but they are own
	// properties and must be listed -- before its other string keys, in that
	// order, as they would have been had the function been built with them, and
	// after the indices, which always come first however late they were added.
	if o.class == ClassFunction && o.fn() != nil && !o.fn().propsMaterialized {
		if !o.getOwn(atomLength).ok() {
			keys = append(keys, atomLength)
		}
		if !o.getOwn(atomName).ok() {
			keys = append(keys, atomName)
		}
	}

	for _, p := range o.keys() {
		if p.flags&(propDeleted|propPrivate) != 0 {
			continue
		}
		if _, isIndex := atoms.arrayIndex(p.key); isIndex {
			continue
		}
		if atoms.IsSymbol(p.key) {
			continue
		}
		keys = append(keys, p.key)
	}

	if includeSymbols {
		for _, p := range o.keys() {
			if p.flags&(propDeleted|propPrivate) != 0 || p.key.IsIndex() {
				continue
			}
			if atoms.IsSymbol(p.key) {
				keys = append(keys, p.key)
			}
		}
	}
	return keys
}

// indexedAtom pairs a key with the index it names, so that keys spelled out as
// names sort with the ones carried in an atom.
type indexedAtom struct {
	atom  Atom
	index uint32
}

func sortIndexedAtoms(a []indexedAtom) {
	sortIndexed[struct{}](a)
}

// ---------------------------------------------------------------------------
// Dense elements
// ---------------------------------------------------------------------------

// elemHole is the marker stored in a dense element slice for an array hole.
// It is the uninitialized value, which cannot otherwise appear in user data.
var elemHole = uninitialized

// isHole reports whether a dense element slot is empty. It compares the
// whole of the value's bits with the hole's: the other uninitialized values
// -- the markers of a Map's or a WeakMap's deleted entries -- are never
// elements, and one comparison keeps elemAt and setElem, which ask it of
// every element the interpreter reads or writes, small enough for Go to
// inline.
func isHole(v Value) bool { return math.Float64bits(v.num) == holeBits }

// holeBits is elemHole's bits: an uninitialized value of payload 0.
const holeBits = tagBase | uint64(KindUninitialized)

// getElem returns a dense element and whether the slot is present: an
// ordinary object's in its record (ordelems.go).
func (o *Object) getElem(i uint32) (Value, bool) {
	if uint(i) >= uint(len(o.elemsOf())) {
		if o.flags&objElemRecord != 0 {
			return o.recordGet(i)
		}
		return Undefined, false
	}
	v := o.elemsOf()[i]
	if isHole(v) {
		return Undefined, false
	}
	if o.flags&objMappedArguments != 0 {
		if u := o.argumentBinding(i); u != nil {
			// The parameter is what the index names; the stored value is only
			// there so that the index exists as a property.
			return u.get(), true
		}
	}
	return v, true
}

// argumentBinding returns the parameter a mapped arguments object's index
// aliases, or nil when the index does not alias one.
func (o *Object) argumentBinding(i uint32) *upvalue {
	d, _ := o.dataOf().(*argumentsData)
	if d == nil || uint(i) >= uint(len(d.mapped)) {
		return nil
	}
	return d.mapped[i]
}

// unmapArgument breaks the alias between an index and its parameter, which
// deleting the property or redefining it as anything but a writable data
// property does.
func (o *Object) unmapArgument(i uint32) {
	if o.flags&objMappedArguments == 0 {
		return
	}
	if d, _ := o.dataOf().(*argumentsData); d != nil && uint(i) < uint(len(d.mapped)) {
		d.mapped[i] = nil
	}
}

// setElem stores a dense element, growing the slice when the write is at or
// just past the end.
//
// A write far past the end would leave a large run of holes, so the object
// falls back to storing the element as an ordinary property instead. The
// threshold bounds the memory a single sparse write can commit.
func (o *Object) setElem(i uint32, v Value) bool {
	if o.flags&objMappedArguments != 0 && uint(i) < uint(len(o.elemsOf())) {
		if u := o.argumentBinding(i); u != nil {
			// The value goes to the parameter, and to the slot as well so that
			// the index stays present.
			u.set(v)
			o.extOf().elems[i] = v
			return true
		}
	}
	o.ownElems()
	switch {
	case uint(i) < uint(len(o.elemsOf())):
		o.extOf().elems[i] = v
		return true
	case uint(i) == uint(len(o.elemsOf())) && o.flags&objHasSparseElements == 0:
		if o.flags&objElemsWatched != 0 {
			elemsBroken[struct{}](o)
		}
		o.extOf().elems = append(o.elemsOf(), v)
		return true
	}

	const maxHoleRun = 1024
	// Unsigned, as the index is: an int is 32 bits on some platforms.
	if uint(i)-uint(len(o.elemsOf())) > maxHoleRun {
		return false
	}
	if o.flags&objElemsWatched != 0 {
		elemsBroken[struct{}](o)
	}
	for uint(len(o.elemsOf())) < uint(i) {
		o.extOf().elems = append(o.elemsOf(), elemHole)
	}
	o.extOf().elems = append(o.elemsOf(), v)
	// Past a run of holes, or on a sparse array: one that may be dense again.
	densify[struct{}](o)
	return true
}

// arrayLength returns an array's length, which is the dense element count plus
// any higher index properties stored sparsely.
func (o *Object) arrayLength() uint32 {
	n := uint32(len(o.elemsOf()))
	if o.flags&objHasSparseElements != 0 && o.arrayExt().arrayLen > n {
		return o.arrayExt().arrayLen
	}
	return n
}

// markSparse moves an array out of dense storage, recording the length it had.
//
// The length has to be remembered rather than derived from the keys present,
// because they no longer tell you: `a.length = 4294967295` leaves an array with
// no keys at all and a length of four billion, and `delete a[a.length - 1]`
// leaves one whose highest key is below its length.
//
// It must be called before the dense elements are moved or dropped.
func (o *Object) markSparse() {
	if o.flags&objHasSparseElements == 0 {
		if o.flags&objElemsWatched != 0 {
			elemsBroken[struct{}](o)
		}
		// Only an array has a length to record: another object's side
		// fields hold its data where an array's hold the length.
		if o.class == ClassArray {
			o.arrayExt().arrayLen = uint32(len(o.elemsOf()))
		}
		o.flags |= objHasSparseElements
	}
}

// noteArrayIndex extends an array's length to cover an index stored outside its
// dense elements.
func (o *Object) noteArrayIndex(i uint32) {
	o.markSparse()
	if i+1 > o.arrayExt().arrayLen {
		o.arrayExt().arrayLen = i + 1
	}
}

// setArrayLength truncates or extends an array.
func (o *Object) setArrayLength(n uint32) {
	o.ownElems()
	switch {
	case uint(n) < uint(len(o.elemsOf())):
		// Truncating releases the discarded values for collection. One
		// element, as a loop shortening an array one at a time takes off,
		// is a store rather than a call of the runtime's bulk clear.
		if uint(n)+1 == uint(len(o.elemsOf())) {
			o.extOf().elems[n] = Value{}
		} else {
			clear(o.elemsOf()[n:])
		}
		o.extOf().elems = o.elemsOf()[:n]
		if o.flags&objHasSparseElements != 0 {
			o.arrayExt().arrayLen = n
		}
	case uint(n) > uint(len(o.elemsOf())):
		if o.flags&objElemsWatched != 0 {
			// Holes, which the protector's code takes for elements as the
			// checks it replaced did.
			elemsBroken[struct{}](o)
		}
		// Extending an array only makes it longer; the new slots are holes.
		// Beyond a short run they are not materialized at all, since a length
		// of four billion is a number rather than four billion holes -- unless
		// the array keeps at least as many elements as holes, as V8 keeps an
		// array's elements fast while they are at least half used: a vector
		// that doubles its storage by its length, as AWFY's Vector does past
		// a thousand elements, had become sparse at each doubling, and every
		// element written to it after a property.
		if holes := uint(n) - uint(len(o.elemsOf())); o.flags&objHasSparseElements == 0 && holes <= max(maxHoleRun, uint(len(o.elemsOf()))) {
			// Grown once to the length, the holes written in: appended one
			// at a time, new Array(4) -- AWFY's Storage makes its trees of
			// them -- had grown its storage three times.
			old := len(o.elemsOf())
			e := slices.Grow(o.elemsOf(), int(holes))[:old+int(holes)]
			for i := old; i < len(e); i++ {
				e[i] = elemHole
			}
			o.extOf().elems = e
		} else {
			o.markSparse()
			o.arrayExt().arrayLen = n
		}
	default:
		if o.flags&objHasSparseElements != 0 {
			o.arrayExt().arrayLen = n
		}
	}
	if o.flags&objHasSparseElements != 0 {
		// Drop any sparse index properties beyond the new length.
		for i, p := range o.keys() {
			if key := p.key; p.flags&propDeleted == 0 && key.IsIndex() && key.Index() >= n {
				o.tombstone(int32(i))
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Function objects
// ---------------------------------------------------------------------------

// funcData holds the internal slots that make an object callable.
type funcData struct {
	// native is set for a function implemented in Go.
	native NativeFunc
	// closure is set for a function compiled from JavaScript source.
	closure *closure

	// name and length back the eponymous properties, which are created lazily
	// because most functions are never asked for them.
	name funcName

	// realm is the realm a built-in belongs to, which it runs in whoever
	// calls it. A compiled function's is its closure's; a bound function has
	// its target's.
	realm *Realm
	// cls is what only a method or a class has (funcClass), nil for any
	// other function: most functions a program makes are closures and
	// arrows, which had carried its three pointers too.
	cls *funcClass
	// ctorRoot is the empty shape the objects the function constructs
	// start from, made when it first constructs one; see siteRoot. It is
	// not in cls with the other constructor's fields: read at every
	// construction, it cost RayTrace 2% there.
	ctorRoot *shape
	// length is the function's length, as its own length property, before
	// one is made, says (propsMaterialized). It is an int32 beside the
	// flags, in what their padding had been: a parameter list, or a
	// built-in's declared length, is never longer.
	length int32
	// ctorKind says how the function responds to `new`. It sits with the
	// flags below, which share its word.
	ctorKind ctorKind
	// propsMaterialized records that name and length have been turned into real
	// properties, after which the synthesized reads must stop -- otherwise
	// deleting one would have no effect.
	propsMaterialized bool
	// protoPending records that an ordinary function still owes the .prototype
	// object it is defined to have. It is built by the first thing that asks,
	// which for most functions is nothing at all.
	protoPending bool

	// mathOp marks a Math function a call applies itself, without a frame,
	// to numbers: one of one number by its place in unaryMath, or max and
	// min of two (mathMax, mathMin); see mathCall.
	mathOp uint8
	// elemOp marks a built-in a call applies without a frame, as it calls
	// nothing and cannot throw: Array.prototype.push or pop, a Map's or a
	// Set's lookup or addition, Math.random; see pureElemOp.
	elemOp uint8
	// iterNext marks a built-in iterator's next -- a Map or Set iterator's,
	// or a generator's -- which a loop over the iterator steps itself,
	// without the result object; see stepIter.
	iterNext uint8

	// arrow marks a function with no bindings of its own. An arrow does not
	// get this, new.target, super or arguments from its call: it uses the ones
	// in scope where it was written, which is the whole reason to reach for
	// one instead of an ordinary function.
	arrow bool
	// bound marks a function produced by Function.prototype.bind.
	bound bool
	// planned records that planCall has decided about the function.
	planned bool
	// callerMade records that a sloppy function's own caller, in standards
	// mode, has been put in its table; see materializeCaller. It is in the
	// flags' padding.
	callerMade bool
	// callOp marks a built-in whose call of one argument the native
	// handlers answer themselves (nativegen's strIntrinsic), by kind
	// (callOpStrUnit, ...): one byte for every other built-in's call to
	// find it is not one, as the at family's elemOps had been. In the
	// flags' padding.
	callOp uint8

	// extra is what only some functions have -- an arrow's surroundings, a
	// bound function's target, the scopes of one made inside a `with` body
	// or beside a direct eval -- or nil. Every built-in and most closures have
	// none, and are the smaller for it.
	extra *funcExtra
	// regCall is the register code a call of the function enters at once
	// (regDirect), or nil; see regPlan.
	regCall *regCode
}

// funcClass is the part of a function only a method or a class has
// (funcData's cls), made when one of its fields is first set.
type funcClass struct {
	// home is the object a method was defined on, which `super` resolves
	// against.
	home *Object
	// superCtor is the class constructor whose prototype super() reads.
	//
	// It is the function rather than the parent because the link is live:
	// Object.setPrototypeOf on a class changes what super() calls. An arrow
	// written inside a derived constructor inherits it, since its super() is
	// the constructor's.
	superCtor *Object
	// fieldInit is a class's instance initializer: the function that installs
	// the private methods and runs the field initializers on a new instance.
	//
	// It is a function of its own rather than a prefix of the constructor
	// because of when it runs. A base class runs it before the body; a derived
	// one runs it inside super(), wherever in the body that call is and however
	// deep in an arrow it was written, and only for the call that binds `this`.
	fieldInit *Object
}

// homeObject is the object a method was defined on, or nil.
func (fd *funcData) homeObject() *Object {
	if c := fd.cls; c != nil {
		return c.home
	}
	return nil
}

// ctorShape is the root of the objects the function constructs, or nil.
func (fd *funcData) ctorShape() *shape { return fd.ctorRoot }

// superCtor is the constructor a derived class's super() calls, or nil.
func (fd *funcData) superCtor() *Object {
	if c := fd.cls; c != nil {
		return c.superCtor
	}
	return nil
}

// fieldInit is a class's instance initializer, or nil.
func (fd *funcData) fieldInit() *Object {
	if c := fd.cls; c != nil {
		return c.fieldInit
	}
	return nil
}

// classPart is fd's funcClass, made if it has none. An arrow's, and a
// direct eval's, is its maker's, shared, as what super means in it is the
// maker's: one written to is first made its own.
func (fd *funcData) classPart() *funcClass {
	switch {
	case fd.cls == nil:
		fd.cls = &funcClass{}
	case fd.arrow:
		c := *fd.cls
		fd.cls = &c
	}
	return fd.cls
}

func (fd *funcData) setHomeObject(o *Object) {
	if o != nil || fd.cls != nil {
		fd.classPart().home = o
	}
}

func (fd *funcData) setCtorShape(s *shape) { fd.ctorRoot = s }

func (fd *funcData) setSuperCtor(o *Object) {
	if o != nil || fd.cls != nil {
		fd.classPart().superCtor = o
	}
}

func (fd *funcData) setFieldInit(o *Object) {
	if o != nil || fd.cls != nil {
		fd.classPart().fieldInit = o
	}
}

// funcExtra is the part of a function's data that only some functions
// have; see funcData.extra.
type funcExtra struct {
	// lexThis holds what an arrow captured of this from the frame that
	// created it; its new.target, which few arrows read, is in rare
	// (newTarget).
	lexThis Value
	// lexThisRef is the binding an arrow captured when it was created inside a
	// derived constructor, where `this` is not a value until super() runs.
	lexThisRef *thisBinding
	// rare is what few functions have: the scopes of a function made in a
	// with body or after a direct eval, and what a bound function calls.
	// It is apart, so that an arrow, which has a funcExtra in its own
	// allocation, does not carry it: an arrow capturing a binding of its
	// maker's had been 464 bytes, in Go's 480-byte size class, and DeltaBlue
	// and Havlak make one for each forEach and each loop over a set.
	rare *funcRare
}

// newTarget is the new.target an arrow captured: undefined but for one
// whose body can read it, made inside a construction (setNewTarget).
func (e *funcExtra) newTarget() Value {
	if r := e.rare; r != nil {
		return r.lexNewTarget
	}
	return Undefined
}

// setNewTarget has the arrow capture v as its new.target.
func (e *funcExtra) setNewTarget(v Value) {
	if v.IsUndefined() && e.rare == nil {
		return
	}
	if e.rare == nil {
		e.rare = &funcRare{}
	}
	e.rare.lexNewTarget = v
}

// funcRare is the part of a funcExtra that only a few functions have.
type funcRare struct {
	// lexEvalVars is where a direct eval had put the bindings it declared in
	// the function this one was created inside, which this one can still see.
	lexEvalVars *Object
	// lexWith are the `with` objects in scope where the function was created.
	// Names in its body resolve against them, so they outlive the frame that
	// pushed them.
	lexWith []*Object
	// lexNewTarget is an arrow's captured new.target (funcExtra's
	// newTarget).
	lexNewTarget Value

	// boundTarget, boundThis and boundArgs are set for a function produced by
	// Function.prototype.bind.
	boundTarget *Object
	boundThis   Value
	boundArgs   []Value
}

// with is lexWith, for a function that has any.
func (x *funcExtra) with() []*Object {
	if x == nil || x.rare == nil {
		return nil
	}
	return x.rare.lexWith
}

// evalVars is lexEvalVars, for a function that has them.
func (x *funcExtra) evalVars() *Object {
	if x == nil || x.rare == nil {
		return nil
	}
	return x.rare.lexEvalVars
}

// captureScopes detaches the inline scope before a closure or direct
// eval can keep it past another push or the frame's return.
//
//go:noinline
func (f *frame) captureScopes() *funcRare {
	if len(f.withScopes) == 0 && f.evalVars == nil {
		return nil
	}
	if len(f.withScopes) == 1 && &f.withScopes[0] == &f.scope[0] {
		f.withScopes = []*Object{f.scope[0]}
		f.scope[0] = nil
	}
	return &funcRare{lexWith: f.withScopes, lexEvalVars: f.evalVars}
}

// boundExtra is a bound function's funcExtra and funcRare, made in one
// allocation.
type boundExtra struct {
	funcExtra
	r funcRare
}

type ctorKind uint8

const (
	// ctorNone marks a function that cannot be constructed: an arrow, a method,
	// an accessor or most native functions.
	ctorNone ctorKind = iota
	ctorBase
	ctorDerived
)

// NativeFunc is a function implemented in Go.
//
// It returns a value and an error. Returning an error is how a native
// implementation throws: the interpreter converts it into a JavaScript
// exception, preserving a *Thrown unchanged so that a thrown JavaScript value
// survives a trip through Go code.
type NativeFunc func(rt *Runtime, this Value, args []Value) (Value, error)

// fn returns the object's function data, or nil if it is not callable.
func (o *Object) fn() *funcData {
	f, _ := o.dataOf().(*funcData)
	return f
}
