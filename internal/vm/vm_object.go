package vm

import (
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Class identifies an object's exotic behaviour. Values 0..63 map 1-to-1 to
// heap.Kind so the 1-byte Kind at offset 0 of every engine-heap object header
// IS the object's Class:
//   - ClassObject (0)   -> heap.KindObject (16 B ObjectHeader, or 32 B ExoticHeader if objHasExt)
//   - ClassArray (1)    -> heap.KindArray (32 B ArrayHeader)
//   - ClassFunction (2) -> heap.KindFunction (48 B FunctionHeader)
//   - ClassError (3)..  -> heap.KindExotic..63 (32 B ExoticHeader)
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
	ClassModuleNamespace
	ClassJSONObject
	ClassCursor
)

// propFlags holds a property's attributes.
type propFlags uint8

const (
	propWritable propFlags = 1 << iota
	propEnumerable
	propConfigurable
	propAccessor
	propDeleted
	propPrivate
	propNamespaceExport
	propUninit
)

// propTaken says, of a global object's writable binding, that compiled code
// has taken it as constant, or may (globalConstant): the handlers and baseline
// code, whose store of a site that has given up writes a property in the
// object's own table in place, leave such a one to Go, which ends the
// constancy first (globalWritten). It is the bit of propNamespaceExport, which
// only an accessor of a module's namespace has, none of them writable.
const propTaken = propNamespaceExport

// propDefault is the attribute set for an ordinary assignment.
const propDefault = propWritable | propEnumerable | propConfigurable

// Object is a 32-bit compressed engine-heap reference to a JS object inside
// Runtime.heap (Kind 0..63). Zero (Object(0)) represents nil/none.
type Object uint32

// accessor is a 32-bit compressed engine-heap reference to a 16-byte
// KindAccessor getter/setter pair inside Runtime.heap.
type accessor uint32

// Property is one own property of an object, as a value.
type Property struct {
	key   Atom
	flags propFlags
	value Value
}

func (p *Property) isAccessor() bool       { return p.flags&propAccessor != 0 }
func (p *Property) getterSetter() accessor { return p.value.accessorPair() }

// propKey is a property's key and attributes kept in a shape.
type propKey struct {
	key   Atom
	flags propFlags
}

func (k propKey) isAccessor() bool { return k.flags&propAccessor != 0 }

// ownProp is an object's own property located at slot i (-1 if absent).
// It is a stack-only return value carrying r so callers can read and write
// through Runtime.heap barriers without changing call sites.
type ownProp struct {
	r *Runtime
	o Object
	i int32
}

func (p ownProp) ok() bool               { return p.i >= 0 }
func (p ownProp) value() Value           { return p.r.objValAt(p.o, int(p.i)) }
func (p ownProp) flags() propFlags       { return p.r.objShape(p.o).keys[p.i].flags }
func (p ownProp) isAccessor() bool       { return p.flags()&propAccessor != 0 }
func (p ownProp) getterSetter() accessor { return p.value().accessorPair() }
func (p ownProp) setValue(v Value)       { p.r.storeProp(p.o, p.i, v) }
func (p ownProp) setFlags(f propFlags)   { p.r.objSetFlagsAt(p.o, p.i, f) }

// objFlags holds per-object booleans stored in ObjectHeader.Aux16 (+2).
type objFlags uint16

const (
	objExtensible objFlags = 1 << iota
	objArrayLengthWritable
	objHasSparseElements
	objMappedArguments
	objHasExt
	objHasData
	objHTMLDDA
	objSharedElems
	objEvalVars
	objImmutableProto
	objProtoMet
	objPolyProto
	objInlineProps
	objGlobalBindings
	objElemsWatched
	objElemRecord
)

// The heap clears it as it moves the values (heap.SetObjectPropStore).
var _ [0]struct{} = [uint16(objInlineProps) ^ heap.ObjFlagInlineProps]struct{}{}

// linearScanLimit is the property count below which lookup scans keys linearly.
const linearScanLimit = 8

// fewDeleted is how many marks of deleted properties a table may keep whatever is
// left in it (mostlyDeleted): with an object of few properties, whose new table
// costs as much as four or five deletions, that cost comes once in so many.
const fewDeleted = 4 * linearScanLimit

// maxHoleRun is the longest run of holes an array writes into dense elements.
const maxHoleRun = 1024

// maxBlockRoom is the maximum inline property count allocated beside an object header.
const maxBlockRoom = 78

// ---------------------------------------------------------------------------
// Object constructors on Runtime.heap
// ---------------------------------------------------------------------------

// newObj returns a bare object with the given prototype and class.
func (r *Runtime) newObj(proto Object, class Class) Object {
	flags := objExtensible
	if class == ClassArray {
		flags |= objArrayLengthWritable
	}
	if class == ClassObject {
		return r.newObjWithRoom(proto, 0)
	}
	return r.newObjExt(proto, class, flags)
}

// newObjWithRoom creates an ordinary object with room for as many properties:
// the first past them has all of them moved to a store of their own, as the
// first of an object with no room has it made.
func (r *Runtime) newObjWithRoom(proto Object, room uint8) Object {
	if r.polyable(proto) {
		return r.newPolyObject(proto, 1)
	}
	ref, err := r.heap.AllocObjectWithFlags(r.layoutNumber(r.rootFor(ClassObject, proto)), room, uint16(objExtensible))
	if err != nil {
		return 0
	}
	return Object(ref)
}

// newCreated creates an ordinary object with prototype proto (Object.create):
// newObj's, but with the room the objects made on proto came to need.
func (r *Runtime) newCreated(proto Object) Object {
	if proto == 0 {
		return r.newObj(0, ClassObject)
	}
	if r.polyable(proto) {
		return r.newPolyObject(proto, 1)
	}
	h := r.head(proto)
	met := headFlags(h)&objProtoMet != 0
	if s := r.headShape(h); headFlags(h)&objPolyProto != 0 || s != nil && !s.unique {
		r.optimizeAsPrototype(proto)
	}
	root := r.rootFor(ClassObject, proto)
	switch {
	case root != nil && root.slack != 0:
		return r.newShapedLiteral(root, ClassObject, min(int(root.slack), maxSlack))
	case root == nil || !met:
		// A prototype met now for the first time: the root was a layout for
		// one object alone (firstRoot), and is another when asked for again.
		return r.newObj(proto, ClassObject)
	}
	ref, err := r.heap.AllocObjectWithFlags(r.layoutNumber(root), 0, uint16(objExtensible))
	if err != nil {
		return 0
	}
	return Object(ref)
}

// newObjExt returns an object with side fields (ArrayHeader, FunctionHeader, or ExoticHeader).
func (r *Runtime) newObjExt(proto Object, class Class, flags objFlags) Object {
	s := r.rootFor(class, proto)
	sid := r.layoutNumber(s)
	if class == ClassArray {
		ref, err := r.heap.AllocArrayWithFlags(sid, 0, uint16(flags|objHasExt))
		if err != nil {
			return 0
		}
		return Object(ref)
	}
	if class == ClassFunction {
		ref, err := r.heap.AllocFunction(sid, 0, 0)
		if err != nil {
			return 0
		}
		r.heap.ObjectHeader(ref).Aux16 = uint16(flags | objHasExt | objHasData)
		return Object(ref)
	}
	if class == ClassTypedArray {
		panic("vm: a typed array made without its data (newViewOf)")
	}
	ref, err := r.heap.AllocExotic(heap.Kind(class), sid, 0, uint16(flags|objHasExt|objHasData))
	if err != nil {
		return 0
	}
	return Object(ref)
}

// newLiteralObject returns an object about to be given n properties.
func (r *Runtime) newLiteralObject(proto Object, class Class, n int) Object {
	return r.newShapedLiteral(r.rootFor(class, proto), class, n)
}

// newShapedLiteral allocates an object of shape s with room for n inline properties.
func (r *Runtime) newShapedLiteral(s *shape, class Class, n int) Object {
	if n <= 0 {
		n = 3
	}
	sid := r.layoutNumber(s)
	if n <= maxBlockRoom && class == ClassObject {
		ref, err := r.heap.AllocObjectWithFlags(sid, uint8(n), uint16(objExtensible|objInlineProps))
		if err != nil {
			return 0
		}
		return Object(ref)
	}
	if class != ClassObject {
		inlineCap := uint8(min(n, maxBlockRoom))
		ref, err := r.heap.AllocExotic(heap.Kind(class), sid, inlineCap, uint16(objExtensible|objHasExt|objHasData|objInlineProps))
		if err != nil {
			return 0
		}
		return Object(ref)
	}
	ref, err := r.heap.AllocObjectWithFlags(sid, 0, uint16(objExtensible))
	if err != nil {
		return 0
	}
	o := Object(ref)
	_ = r.heap.ObjReserveProps(ref, uint32(n))
	if s != nil {
		r.noteApart(o, apartMade)
	}
	return o
}

// newShapedRecord allocates an object of shape s with room for n properties,
// whose record of its index keys, once it has one, is made with room for rec
// values (recordAdd), or a first store's where rec is 0. The record is an
// object of its own, so that one never given an index costs nothing for it.
func (r *Runtime) newShapedRecord(s *shape, class Class, n, rec int) Object {
	return r.withRecordRoom(r.newShapedLiteral(s, class, max(n, 1)), rec)
}

// withRecordRoom is o, an ordinary object just made, or 0, told the room its
// record is to be made with.
func (r *Runtime) withRecordRoom(o Object, rec int) Object {
	if o != 0 && rec != 0 {
		r.heap.ObjSetRecordRoom(heap.Ref(o), uint16(min(rec, recordWordRoom)))
	}
	return o
}

func (r *Runtime) newRoomyObject(s *shape, class Class, n int) Object {
	if n > maxBlockRoom && jitApartBreaks(s) {
		n = maxBlockRoom
	}
	return r.newShapedLiteral(s, class, n)
}

// newRoomyRecord is newRoomyObject with newShapedRecord's room for a record.
func (r *Runtime) newRoomyRecord(s *shape, class Class, n, rec int) Object {
	return r.withRecordRoom(r.newRoomyObject(s, class, max(n, 1)), rec)
}

// newLiteralPair makes an ordinary object of shape s with its two values inline.
func (r *Runtime) newLiteralPair(s *shape, first, second Value) Object {
	ref, err := r.heap.AllocObjectWithFlags(r.layoutNumber(s), 2, uint16(objExtensible|objInlineProps))
	if err != nil {
		return 0
	}
	r.heap.ObjSetValn(ref, 2)
	r.heap.SetInlineProp(ref, 0, first.HeapValue())
	r.heap.SetInlineProp(ref, 1, second.HeapValue())
	return Object(ref)
}

// objectPair is the JSON parser's fast path for a two-property object.
func (p *jsonParser) objectPair(s *shape, mark int) Object {
	vals := p.scratch[mark:]
	if len(vals) != 2 {
		return p.objectOf(s, mark, 0)
	}
	o := p.rt.newLiteralPair(s, vals[0], vals[1])
	clear(vals)
	p.scratch = p.scratch[:mark]
	if verifyShapes {
		p.rt.checkShape(o)
	}
	return o
}

// newErrorObject allocates a ClassError object with inline slots and a Thrown payload.
func (r *Runtime) newErrorObject(proto Object) Object {
	s := r.rootFor(ClassError, proto)
	sid := r.layoutNumber(s)
	ref, err := r.heap.AllocExotic(heap.Kind(ClassError), sid, 3, uint16(objExtensible|objInlineProps|objHasExt|objHasData))
	if err != nil {
		return 0
	}
	o := Object(ref)
	t := &Thrown{rt: r, errorDetails: &errorDetails{}}
	r.objSetData(o, t)
	return o
}

// TracePayload traces the thrown JS value and captured stack trace held by an
// Error's Thrown payload.
func (t *Thrown) TracePayload(v *heap.Visitor) {
	if t != nil {
		v.VisitValue(t.Value.HeapValue())
		if t.errorDetails != nil {
			t.errorDetails.trace.TracePayload(v)
		}
	}
}

// elemsFit stops the script where n elements are more than an array's storage, or a
// table's, can hold. It is asked before anything is changed: all is then as it was, and
// the runtime goes on with the host's next call.
func (r *Runtime) elemsFit(n int64) error {
	if n <= int64(r.heap.MaxElems()) {
		return nil
	}
	return r.elemsPast()
}

// elemsPast is what elemsFit stops the script with, apart so that that is inlined.
//
//go:noinline
func (r *Runtime) elemsPast() error {
	return r.stopAtMost("array", int(r.heap.MaxElems()), "elements")
}

// newArrObj returns an array about to be given n elements, no more than fit (elemsFit).
func (r *Runtime) newArrObj(proto Object, n int) Object {
	s := r.rootFor(ClassArray, proto)
	sid := r.layoutNumber(s)
	ref, err := r.heap.AllocArrayWithFlags(sid, 0, uint16(objExtensible|objArrayLengthWritable|objHasExt))
	if err != nil {
		return 0
	}
	o := Object(ref)
	if n > 0 {
		store, err := r.heap.AllocValueArray(heap.KindValueArray, roomFor(n))
		if err != nil {
			panic(err)
		}
		dst := unsafe.Slice((*Value)(unsafe.Add(r.heap.Ptr(store), heap.ValueArrayHdrSize)), n)
		clear(dst)
		r.heap.ValueArrayHeader(store).InitLen = uint32(n)
		r.heap.ObjSetElems(ref, store)
	}
	return o
}

// newArrRoom returns an empty array with room for room elements, which holds
// whatever its memory did.
func (r *Runtime) newArrRoom(proto Object, room int) Object {
	o := r.newArrObj(proto, 0)
	if o != 0 && room > 0 {
		store, err := r.heap.AllocValueArray(heap.KindValueArray, roomFor(room))
		if err != nil {
			panic(err)
		}
		r.heap.ObjSetElems(heap.Ref(o), store)
	}
	return o
}

// newMatchResult returns a match's array with inline room for index/input/groups/indices
// and n dense elements.
func (r *Runtime) newMatchResult(proto Object, n int, indices bool) Object {
	s := r.rootFor(ClassArray, proto)
	sid := r.layoutNumber(s)
	inlineCap := uint8(3)
	if indices {
		inlineCap = 4
	}
	const flags = uint16(objExtensible | objArrayLengthWritable | objInlineProps | objHasExt)
	var ref heap.Ref
	var err error
	if n > 0 {
		ref, _, err = r.heap.AllocArrayOf(sid, inlineCap, flags, uint32(n))
	} else {
		ref, err = r.heap.AllocArrayWithFlags(sid, inlineCap, flags)
	}
	if err != nil {
		return 0
	}
	return Object(ref)
}

// newGoFuncObject creates the object of a function of Go's with the captures
// given, which lie in it (captured), and returns its funcData.
func (r *Runtime) newGoFuncObject(captures ...Value) (Object, *funcData) {
	var fd *funcData
	if r.building {
		if len(r.funcSlab) == 0 {
			r.funcSlab = make([]funcData, funcSlabSize)
		}
		fd, r.funcSlab = &r.funcSlab[0], r.funcSlab[1:]
	} else {
		fd = &funcData{}
	}
	realm := uint32(0)
	if r.Realm != nil {
		realm = r.Realm.recordID
	}
	sid := r.layoutNumber(r.rootFor(ClassFunction, r.proto.function))
	ref := r.heap.AllocFunctionWithExtern(sid, uint16(objExtensible|objHasExt|objHasData), uint16(len(captures)), realm, fd, unsafe.Sizeof(*fd), funcPayloadSize)
	if ref == heap.RefNull {
		panic("vm: internal slots given an object with no room for them") // as objSetData
	}
	if len(captures) != 0 {
		// It is young, and is told of nothing.
		at := r.heap.FuncValues(ref)
		for i, v := range captures {
			at[i] = v.HeapValue()
		}
	}
	return Object(ref), fd
}

// captured is what the function of Go's o was made with as its ith capture
// (newNativeFuncWith).
func (r *Runtime) captured(o Object, i int) Value {
	return Value(r.heap.FuncValues(heap.Ref(o))[i])
}

// capture is captured of the function that runs.
func (r *Runtime) capture(i int) Value { return r.captured(r.currentCallee(), i) }

// funcSlabSize is how many functions' data are allocated at a time for the
// built-ins.
//
// A realm has hundreds of them and they all live as long as it does, so their
// data are cut from a slab rather than allocated one by one. Nothing made
// after the realm is may be: a function that outlives its neighbours would
// keep the whole slab.
const funcSlabSize = 64

// newScriptFuncObjectInParts creates a callable object whose Go side is fd, its
// own, with room for its captures, none yet, and for room properties, and
// returns where the captures lie.
func (r *Runtime) newScriptFuncObjectInParts(proto Object, class Class, upvalues int, arrow bool, room uint8, fd *funcData) (Object, []upvalue) {
	flags, count := heap.FunctionCaptureCount(upvalues)
	if arrow {
		flags |= heap.FuncFlagArrow
	}
	s := r.rootFor(class, proto)
	sid := r.layoutNumber(s)
	ref, err := r.heap.AllocFunctionWithFlags(sid, room, count, flags)
	if err != nil {
		return 0, make([]upvalue, upvalues)
	}
	r.heap.ObjectHeader(ref).Aux16 = uint16(objExtensible | objHasExt | objHasData)
	if r.Realm != nil && r.Realm.recordID != 0 {
		r.heap.FunctionHeader(ref).Realm = r.Realm.recordID
	}
	o := Object(ref)
	r.objSetData(o, fd)
	return o, r.captures(o)
}

// captures are the cells of the function o's captured bindings, in the order
// of its bytecode.Function's Upvalues; none for no function.
func (r *Runtime) captures(o Object) []upvalue {
	if o == 0 || r.objClass(o) != ClassFunction {
		return nil
	}
	at, n := r.heap.FuncCaptures(heap.Ref(o)) // or some more, none: FuncFlagMany
	return unsafe.Slice((*upvalue)(at), n)
}

// capturesAt is the address of the function o's captures, which it keeps for as
// long as it lives: native code reads them there.
func (r *Runtime) capturesAt(o Object) unsafe.Pointer {
	if o == 0 || r.objClass(o) != ClassFunction {
		return nil
	}
	at, _ := r.heap.FuncCaptures(heap.Ref(o))
	return at
}

// arrowThis is the this that the arrow o captured, where it shares no derived
// constructor's binding.
func (r *Runtime) arrowThis(o Object) Value {
	return Value(*r.heap.FuncArrowThis(heap.Ref(o)))
}

// setArrowThis has the arrow o, just made, capture v as its this.
func (r *Runtime) setArrowThis(o Object, v Value) {
	r.heap.SetFuncArrowThis(heap.Ref(o), v.HeapValue())
}

// isArray reports whether v is an Array (or proxy to an Array), throwing on a revoked proxy.
func (r *Runtime) isArray(v Value) (bool, error) {
	if !v.IsObject() {
		return false, nil
	}
	o := v.Object()
	switch r.objClass(o) {
	case ClassArray:
		return true, nil
	case ClassProxy:
		return r.isArrayOfProxy(o)
	}
	return false, nil
}

// isArrayOfProxy is isArray of the proxy o.
//
//go:noinline
func (r *Runtime) isArrayOfProxy(o Object) (bool, error) {
	for {
		if r.objClass(o) == ClassArray {
			return true, nil
		}
		p := r.proxyOf(o)
		if p == nil {
			return false, nil
		}
		if p.revoked {
			return false, r.throwTypeError("cannot perform an operation on a revoked proxy")
		}
		o = p.target
	}
}

// ---------------------------------------------------------------------------
// Own property access
// ---------------------------------------------------------------------------

type propIndex struct {
	slots     slotTable
	recent    [16]recentKey
	indexKeys bool
	// The first upTo keys of an own layout's array, of room for so many, have
	// been visited by the mark (heap's Visitor.Mark): see unvisited.
	mark       uint32
	room, upTo int32
}

// unvisited is from where on mark, if it is one, has yet to visit the keys of s:
// from own on, or as its index says where that is the keys' (propIndex's unvisited).
//
// Of the index it reads numbers alone. The names there are those of the keys, which
// the layouts that have them visit, so that no barrier is told of an index that a
// layout is given: a new one begins with the first key.
func (s *shape) unvisited(mark uint32, own int) int {
	if x := s.index; mark != 0 && x != nil && s.unique && !s.borrowed {
		return int(x.unvisited(mark, s))
	}
	return own
}

// unvisited is from where on mark has yet to visit the keys of s, an own layout
// whose index x is, and has it that they are visited.
//
// The own layouts an object has had, each change of a remembered one making
// another, share one array and x, and a mark in steps meets those that come while
// it is open one by one: were each to visit all keys, the mark would take longer
// the more keys there are, and meet more of them.
//
// A key is put into the array past all others alone, so that a later layout of
// the object, or the same one told of again (keyTold), visits those that have come
// since. What else is written into it is a property's flags, or the mark of a
// deleted one, which has no key to visit. An insertion between makes the index
// anew (objInsertProp).
//
// The array is told by its room, as layouts from before it was outgrown may live,
// with an array that has keys the later one has lost: no two arrays under one
// index have the same, each being of more than the one it outgrew. A table made
// anew without its deleted properties, whose array may be of as much as an earlier
// one, has an index of its own (objCompact).
//
// A layout that lives is visited by every mark, so that x's is the last one's, or
// 0, which none is; that the marks' numbers go round makes no two alike here.
func (x *propIndex) unvisited(mark uint32, s *shape) int32 {
	if room := int32(cap(s.keys)); x.mark != mark || x.room != room {
		x.mark, x.room, x.upTo = mark, room, 0
	}
	from := min(x.upTo, s.n)
	x.upTo = max(x.upTo, s.n)
	return from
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

type slotTable struct {
	e       []slotEntry
	n, used int
}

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

const (
	slotHomeMul   = 0x9e3779b1
	slotHomeShift = 7
)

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

func (t *slotTable) grow() {
	old := t.e
	t.init(t.n + 1)
	for _, e := range old {
		if e.idx >= 0 {
			t.set(e.key, e.idx)
		}
	}
}

func (t *slotTable) all(f func(Atom, int32)) {
	for _, e := range t.e {
		if e.idx >= 0 {
			f(e.key, e.idx)
		}
	}
}

// add puts key at i. It alone writes the index (del takes a name out), and writes
// slots and recent together: find believes recent that a name is absent, and the
// baseline code's store takes one for absent that is not at the place recent says,
// and adds it, a second time if slots knew of it elsewhere.
func (x *propIndex) add(key Atom, i int32) {
	x.slots.set(key, i)
	x.recent[key&15] = recentKey{key, i}
	if key.IsIndex() || key == atomElemsSlot {
		x.indexKeys = true
	}
}

func (r *Runtime) noIndexKeys(o Object) bool {
	h := r.head(o)
	return r.unindexedTable(h, r.headShape(h))
}

func (r *Runtime) objKeys(o Object) []propKey {
	if o == 0 || o == absentHolder {
		return nil
	}
	h := r.head(o)
	return r.headKeys(h, r.headShape(h))
}

func (r *Runtime) objPropAt(o Object, i int32) Property {
	k := r.objShape(o).keys[i]
	return Property{key: k.key, flags: k.flags, value: r.objValAt(o, int(i))}
}

func (r *Runtime) objSetFlagsAt(o Object, i int32, flags propFlags) {
	s := r.objShape(o)
	if !s.unique && s.keys[i].flags == flags {
		return // most: a layout that others share has nothing to be told
	}
	r.redefined(o, i)
	s = r.objShape(o)
	if s.keys[i].flags == flags {
		return
	}
	if t := s.reconfigured(i, flags); t != nil {
		r.objSetShape(o, t)
		r.noteApart(o, apartMoved)
		if t.index == nil && int(r.objValn(o)) > linearScanLimit {
			r.objBuildIndex(o)
		}
		if verifyShapes {
			r.checkShape(o)
		}
		return
	}
	r.layoutChanged(o)
	r.objShape(o).keys[i].flags = flags
}

// objFindOwn returns the position of an own property in o's table, or -1.
func (r *Runtime) objFindOwn(o Object, key Atom) int32 {
	if o == 0 || o == absentHolder {
		return -1
	}
	h := r.head(o)
	n := r.refs.PropsLen(h)
	if n == 0 {
		return -1
	}
	return r.headShape(h).find(int(n), key)
}

// find returns key's position in the table of an object of the shape s that
// has n properties, or -1; s is nil where n is 0 alone.
func (s *shape) find(n int, key Atom) int32 {
	if n == 0 {
		return -1
	}
	keys := s.keys[:n]
	if x := s.index; x != nil {
		c := &x.recent[key&15]
		if c.key == key {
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
		c.key, c.idx = key, i
		if i >= 0 && (int(i) >= len(keys) || keys[i].key != key || keys[i].flags&propDeleted != 0) {
			return -1
		}
		return i
	}
	for i, k := range keys {
		if k.key == key && k.flags&propDeleted == 0 {
			return int32(i)
		}
	}
	return -1
}

func (r *Runtime) objBuildIndex(o Object) {
	n := int(r.objValn(o))
	x := newPropIndex(n * 2)
	for i, k := range r.objKeys(o) {
		if k.flags&propDeleted == 0 {
			x.add(k.key, int32(i))
		}
	}
	s := r.objShape(o)
	s.index = x
	s.borrowed = false
	r.layoutGrew(x.bytes())
}

func (r *Runtime) objGetOwn(o Object, key Atom) ownProp {
	return ownProp{r: r, o: o, i: r.objFindOwn(o, key)}
}

func (r *Runtime) objGetOwnVisible(o Object, key Atom) ownProp {
	if o == 0 || o == absentHolder {
		return ownProp{r: r, o: o, i: -1}
	}
	h := r.head(o)
	s := r.headShape(h)
	i := s.find(int(r.refs.PropsLen(h)), key)
	if i >= 0 && s.keys[i].flags&propPrivate != 0 {
		i = -1
	}
	return ownProp{r: r, o: o, i: i}
}

func (r *Runtime) reserveProps(o Object, n int) {
	if int(r.objValc(o)) >= n {
		return
	}
	r.reserveTable(o, n)
	if s := r.objShape(o); s != nil {
		if r.building && !s.unique {
			// A built-in function about to be given its properties.
			r.objSetShape(o, newUniqueShape(s.tree, s.proto, nil, nil))
			return
		}
		r.noteApart(o, apartReserved)
	}
}

func (r *Runtime) reserveTable(o Object, n int) {
	if int(r.objValc(o)) >= n {
		return
	}
	// A reservation can move a prototype's table without changing its
	// layout. Break the chains whose code takes the table's address.
	r.objShape(o).protoChanged()
	if r.objFlags(o)&objInlineProps != 0 {
		if s := r.objShape(o); s != nil {
			s.noteGrowth(n)
		}
	}
	_ = r.heap.ObjReserveProps(heap.Ref(o), uint32(n))
}

func (r *Runtime) objSetOwnRaw(o Object, key Atom, value Value, flags propFlags) {
	if key.IsIndex() && r.recordable(o) && r.setOwnRecord(o, key.Index(), value, flags) {
		return
	}
	if i := r.objFindOwn(o, key); i >= 0 {
		r.objSetFlagsAt(o, i, flags)
		r.storeProp(o, i, value)
		return
	}
	if r.objClass(o) == ClassArray && key.IsIndex() {
		r.objMarkSparse(o)
	}
	if key == atomLength && r.objClass(o) == ClassTypedArray {
		// Here, where every way to give it one comes: no layout holds a
		// typed array's properties for a cache or native code to add one.
		r.ownLengthAdded(o)
	}
	r.objAppendProp(o, Property{key: key, flags: flags, value: value})
}

func (r *Runtime) objPrependProps(o Object, ps []Property) {
	if r.objFn(o) == nil {
		panic("prependProps on an object that is no function")
	}
	if len(ps) == 0 {
		return
	}
	for i := len(ps) - 1; i >= 0; i-- {
		r.objInsertProp(o, 0, ps[i])
	}
}

func (r *Runtime) leaveInlineProps(o Object, more int) {
	n := int(r.objValn(o))
	c := int(r.objValc(o))
	if s := r.objShape(o); s != nil {
		s.noteGrowth(n + more)
	}
	_ = r.heap.ObjReserveProps(heap.Ref(o), uint32(max(2*c+more, n+more)))
}

func (r *Runtime) objInsertProp(o Object, at int, p Property) {
	if r.objFn(o) == nil {
		panic("insertProp on an object that is no function")
	}
	if at >= int(r.objValn(o)) {
		r.objAppendProp(o, p)
		return
	}
	r.layoutChanged(o)
	if r.objFlags(o)&objInlineProps != 0 && r.objValn(o) == r.objValc(o) {
		r.leaveInlineProps(o, 1)
	}
	r.objInsertVal(o, at, p.value)
	s := r.objShape(o)
	r.keyTold(s)
	room := cap(s.keys)
	s.keys = slices.Insert(s.keys[:s.n], at, propKey{p.key, p.flags})
	if cap(s.keys) != room && !s.loose {
		s.keysMade()
	}
	s.n = int32(r.objValn(o))
	if r.shapeIndex(o) != nil || int(r.objValn(o)) > linearScanLimit {
		r.objBuildIndex(o)
	}
}

func (r *Runtime) objAppendProp(o Object, p Property) {
	if !r.heap.ObjAppendPropInRoom(heap.Ref(o), p.value.HeapValue()) {
		r.outgrowProps(o)
		r.objAppendVal(o, p.value)
	}
	r.shapeAdded(o, propKey{p.key, p.flags})
}

func (r *Runtime) outgrowProps(o Object) {
	if r.objFlags(o)&objInlineProps != 0 {
		r.leaveInlineProps(o, 1)
	} else {
		_ = r.heap.ObjReserveProps(heap.Ref(o), r.objValn(o)+1)
	}
	s := r.objShape(o)
	if s == nil || s.unique || s.loose || s.tree.keyed == o {
		return
	}
	root := s.root()
	limit := root.roomLimit()
	if int(root.slack) >= limit {
		return
	}
	n := int(r.objValn(o)) + 1
	for c := s.next; c != nil && n < limit; c = c.next {
		n = int(c.n)
	}
	root.growRoom(n)
}

func (r *Runtime) objDeleteOwn(o Object, key Atom) bool {
	h := r.head(o)
	s := r.headShape(h)
	i := s.find(int(r.refs.PropsLen(h)), key)
	if i < 0 {
		return true // deleting an absent property succeeds
	}
	if s.keys[i].flags&propConfigurable == 0 {
		return false
	}
	if !s.unique && !s.loose && s.parent != nil && i == s.n-1 &&
		(headClass(h) != ClassFunction || key != atomName && key != atomLength) {
		// Not a function without its name or length: the functions that
		// still answer those themselves have the layout it would go back to
		// (objSynthesizes).
		r.objDropLast(o, h, s)
		return true
	}
	if s.mostlyDeleted(1) && headFlags(h)&objGlobalBindings == 0 {
		r.objCompact(o, h, s, i)
		return true
	}
	r.objTombstone(o, h, s, i)
	return true
}

// objDropLast takes the last property from o, whose header is h and whose
// shared layout is s: o goes back to the layout s was grown from.
func (r *Runtime) objDropLast(o Object, h *heap.ObjectHeader, s *shape) {
	if i := s.n - 1; h.Valn != 255 {
		*r.headSlot(h, i) = Undefined // as objSetValn, the header read once
		h.Valn = uint8(i)
	} else {
		r.objSetValn(o, uint32(i))
	}
	id := s.parent.recordID // layoutNumber's, which is not inlined
	if id == 0 {
		id = r.layoutNumbered(s.parent)
	}
	h.Aux32 = id
	r.layoutTold(o, h)
	if headFlags(h)&objInlineProps == 0 {
		r.noteApart(o, apartMoved)
	}
	if verifyShapes {
		r.checkShape(o)
	}
}

// objTombstone leaves a mark for the property at i of o, whose header is h and
// whose layout is s.
func (r *Runtime) objTombstone(o Object, h *heap.ObjectHeader, s *shape, i int32) {
	key := s.keys[i].key
	if jitBuilt && headFlags(h)&objGlobalBindings != 0 {
		r.globalDeleted(o, i)
	}
	r.layoutChanged(o)
	s = r.headShape(h)
	s.keys[i] = propKey{key: atomEmpty, flags: propDeleted}
	*r.headSlot(h, i) = 0 // a number, which no barrier is told of
	if x := s.index; x != nil && !s.borrowed {
		x.slots.del(key)
	}
}

// mostlyDeleted reports whether, with more of its properties deleted, a table of the
// layout s has more marks of deleted ones than properties, and more than fewDeleted:
// then its next deletion takes the marks out (objCompact). So many deletions pay for
// the new table, and a table stays as large as what is in it, however much has gone
// through it.
//
// It is asked of a layout with an index of its own, which counts the properties. A
// borrowed one still has those deleted since; the next addition makes another.
func (s *shape) mostlyDeleted(more int) bool {
	x := s.index
	if x == nil || s.borrowed || !s.unique || s.loose || s.tree == nil || s.tree.building {
		return false
	}
	live := x.slots.n - more
	return int(s.n)-live > max(live, fewDeleted)
}

// objCompact deletes the property at gone of o, if that is not -1, and takes the
// marks of the deleted ones out of its table: those after them move down, their
// order as it was. s is o's layout, its own, and h its header.
//
// Whoever keeps a place in a table keeps the layout it is of, or a validity cell, or
// compares the name there. So o is given another layout, though no cache has
// remembered this one: a function of Go's may hold it over a call of the script's. s
// stays as it was, with its keys and its index, for those that have it.
//
// The object has the new count of values with the old layout for a while, in which
// ObjShrinkProps allocates: an allocation never collects, and there is no safepoint
// here. The value of the property that goes is overwritten, or cleared as those past
// the end are (ObjSetValn); no barrier is told of what goes.
//
// With the global object's bindings, a module's and the scripts' lexical ones, a
// place is kept by itself. The global object's deleted ones keep theirs for that
// (propCache); of the others none is ever deleted.
//
//go:noinline
func (r *Runtime) objCompact(o Object, h *heap.ObjectHeader, s *shape, gone int32) {
	if t := r.test; t != nil {
		if t.keepDeleted {
			if gone >= 0 {
				r.objTombstone(o, h, s, gone)
			}
			return
		}
		t.compacted++
	}
	s.protoChanged()
	// Room for as many again as there are places at least, and never none: a
	// function's length is looked for at the first (native code's ownLength).
	keys := make([]propKey, 0, max(2*s.index.slots.n, linearScanLimit))
	for i, k := range s.keys[:s.n] {
		if k.flags&propDeleted != 0 || int32(i) == gone {
			continue
		}
		if n := len(keys); n != i {
			r.storeProp(o, int32(n), r.headVal(h, int32(i)))
		}
		keys = append(keys, k)
	}
	r.objSetValn(o, uint32(len(keys)))
	r.heap.ObjShrinkProps(heap.Ref(o))
	ns := newUniqueShape(s.tree, s.proto, keys, nil)
	passSide[struct{}](ns, s)
	r.objSetShape(o, ns)
	if len(keys) > linearScanLimit {
		r.objBuildIndex(o)
	}
	if verifyShapes {
		r.checkShape(o)
	}
}

func (r *Runtime) objOwnKeys(o Object, includeSymbols bool, atoms *atomTable) []Atom {
	elems := r.objElems(o)
	keys := make([]Atom, 0, len(elems)+int(r.objValn(o))+2)
	cls := r.objClass(o)

	if cls == ClassTypedArray {
		if t, ok := r.objData(o).(*typedArrayData); ok {
			for i := 0; i < t.count(); i++ {
				keys = append(keys, atoms.indexAtom(uint32(i)))
			}
		}
	}

	if cls == ClassStringWrapper {
		if sb, ok := r.objData(o).(*stringBox); ok && sb != nil {
			for i := 0; i < r.strLen(sb.s); i++ {
				keys = append(keys, atoms.indexAtom(uint32(i)))
			}
		}
	}

	dense := len(keys)
	for i, v := range elems {
		if isHole(v) {
			continue
		}
		keys = append(keys, atoms.indexAtom(uint32(i)))
	}
	if r.objHasRecord(o) {
		for _, i := range r.recIndices(o, nil) {
			keys = append(keys, Atom(atomIndexTag|i))
		}
	}

	var indexKeys []indexedAtom
	symbols := false
	props := r.objKeys(o)
	for _, p := range props {
		if p.flags&propDeleted != 0 {
			continue
		}
		if index, symbol := atoms.namesIndex(p.key); index {
			ix, _ := atoms.arrayIndex(p.key)
			indexKeys = append(indexKeys, indexedAtom{p.key, ix})
		} else if symbol {
			symbols = true
		}
	}
	if len(indexKeys) > 0 {
		sortIndexedAtoms(indexKeys)
		el := append([]Atom(nil), keys[dense:]...)
		keys = keys[:dense]
		i := 0
		for _, k := range indexKeys {
			for i < len(el) && el[i].Index() < k.index {
				keys = append(keys, el[i])
				i++
			}
			keys = append(keys, k.atom)
		}
		keys = append(keys, el[i:]...)
	}

	if cls == ClassArray {
		keys = append(keys, atomLength)
	}
	if cls == ClassStringWrapper && !r.objGetOwn(o, atomLength).ok() {
		if _, ok := r.objData(o).(*stringBox); ok {
			keys = append(keys, atomLength)
		}
	}

	if cls == ClassFunction {
		if fd := r.objFn(o); fd != nil && !fd.propsMaterialized {
			if !r.objGetOwn(o, atomLength).ok() {
				keys = append(keys, atomLength)
			}
			if !r.objGetOwn(o, atomName).ok() {
				keys = append(keys, atomName)
			}
		}
	}

	for _, p := range props {
		if p.flags&(propDeleted|propPrivate) != 0 {
			continue
		}
		if symbols || len(indexKeys) != 0 {
			if index, symbol := atoms.namesIndex(p.key); index || symbol {
				continue
			}
		}
		keys = append(keys, p.key)
	}

	if includeSymbols && symbols {
		for _, p := range props {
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

const elemHole Value = Value(tagHole)

func isHole(v Value) bool { return v == elemHole }

const holeBits = tagHole

func (r *Runtime) objGetElem(o Object, i uint32) (Value, bool) {
	h := r.head(o)
	f := headFlags(h)
	if f&objHasExt == 0 || i >= r.refs.ElemsLen(h) {
		if f&objElemRecord != 0 {
			return r.recGetRef(r.recordRefIn(o, h, r.headShape(h)), i)
		}
		return Undefined, false
	}
	v := Value(r.refs.Elem(h, i))
	if isHole(v) {
		return Undefined, false
	}
	if f&objMappedArguments != 0 {
		if u := r.objArgumentBinding(o, i); u != 0 {
			return r.getUpval(u), true
		}
	}
	return v, true
}

func (r *Runtime) objArgumentBinding(o Object, i uint32) upvalue {
	d, _ := r.objData(o).(*argumentsData)
	if d == nil || uint(i) >= uint(len(d.mapped)) {
		return 0
	}
	return d.mapped[i]
}

func (r *Runtime) objUnmapArgument(o Object, i uint32) {
	if r.objFlags(o)&objMappedArguments == 0 {
		return
	}
	if d, _ := r.objData(o).(*argumentsData); d != nil && uint(i) < uint(len(d.mapped)) {
		d.mapped[i] = 0
	}
}

// objOwnElems gives o, an object, elements of its own if it shares them.
func (r *Runtime) objOwnElems(o Object) {
	if headFlags(r.head(o))&objSharedElems != 0 {
		r.objUnshareElems(o)
	}
}

func (r *Runtime) objUnshareElems(o Object) {
	if oldStore := r.heap.ObjElemsStore(heap.Ref(o)); oldStore != heap.RefNull {
		hdr := r.heap.ValueArrayHeader(oldStore)
		if hdr.Aux32 < sharedGiveUp {
			hdr.Aux32++
		}
	}
	r.objOwnFirst(o, r.heap.ObjElemsLen(heap.Ref(o)))
}

// objOwnFirst gives o, which shares its elements, the first n of them as its own.
func (r *Runtime) objOwnFirst(o Object, n uint32) {
	if _, err := r.heap.OwnArrayElems(heap.Ref(o), n, true); err != nil {
		panic(err) // o shares them still
	}
	r.objClearFlags(o, objSharedElems)
}

// objAppendElem adds v at the end of o's elements, and reports whether it did. Where o has
// as many as fit it keeps those and the script is stopped (elemsFit): what called goes no
// further, and native code and a call without a frame leave the rest to the interpreter,
// which ends the script there.
func (r *Runtime) objAppendElem(o Object, v Value) bool {
	return r.heap.ObjAppendElem(heap.Ref(o), v.HeapValue()) || r.objAppendElemGrow(o, v)
}

// objAppendElemGrow is objAppendElem into storage it makes.
//
//go:noinline
func (r *Runtime) objAppendElemGrow(o Object, v Value) bool {
	n := r.heap.ObjElemsLen(heap.Ref(o))
	if r.elemsFit(int64(n)+1) != nil {
		return false
	}
	store, err := r.heap.ObjEnsureElemsCap(heap.Ref(o), n+1)
	if err != nil {
		panic(err)
	}
	r.heap.ValueArrayHeader(store).InitLen = n + 1
	r.heap.ObjSetElemsLen(heap.Ref(o), n+1)
	r.heap.StoreElem(store, n, v.HeapValue())
	return true
}

// appendResult is objAppendElem to the result of a built-in that writes as many
// elements as a length the script chose says, between which code of the
// script's may run, and throw. So the storage grows as they come, whatever the
// length, and the script is stopped where it finds no room to: an allocation
// that fails would close the runtime.
func (r *Runtime) appendResult(o Object, v Value) error {
	if r.heap.ObjAppendElem(heap.Ref(o), v.HeapValue()) {
		return nil
	}
	// Grown to half as much again at the most (ObjEnsureElemsCap), but where
	// it is small.
	n := int64(r.heap.ObjElemsLen(heap.Ref(o)))
	if n >= 1<<16 && !r.heap.Fits(uint64((n+n/2+16)*valueSize)) {
		return r.stop(r.SpentError())
	}
	if !r.objAppendElemGrow(o, v) {
		return r.stopped
	}
	return nil
}

// objAppendElems is objAppendElem of each of vs, its storage made once.
func (r *Runtime) objAppendElems(o Object, vs []Value) bool {
	return r.heap.AppendElems(r.head(o), heapValues(vs)) || r.objAppendElemsGrow(o, vs)
}

// objAppendElemsGrow is objAppendElems into storage it makes, all of vs or, where they
// do not fit, none (objAppendElemGrow).
//
//go:noinline
func (r *Runtime) objAppendElemsGrow(o Object, vs []Value) bool {
	if len(vs) == 0 {
		return true
	}
	n := r.heap.ObjElemsLen(heap.Ref(o))
	if r.elemsFit(int64(n)+int64(len(vs))) != nil {
		return false
	}
	to := n + uint32(len(vs))
	store, err := r.heap.ObjEnsureElemsCap(heap.Ref(o), to)
	if err != nil {
		panic(err)
	}
	r.heap.ObjSetElemsLen(heap.Ref(o), to)
	copy(r.objElems(o)[n:], vs)
	r.heap.StoreElemRange(store, n, to)
	return true
}

// objSetElem stores v at o's index i and reports whether it did: not where the element is
// to be a property, and not where the script is stopped (objAppendElem), which one that
// goes on to make the property asks first.
func (r *Runtime) objSetElem(o Object, i uint32, v Value) bool {
	flags := r.objFlags(o)
	if flags&(objMappedArguments|objSharedElems) != 0 {
		if flags&objMappedArguments != 0 && uint(i) < uint(len(r.objElems(o))) {
			if u := r.objArgumentBinding(o, i); u != 0 {
				r.storeUpval(u, v)
				r.storeElem(o, i, v)
				return true
			}
		}
		r.objOwnElems(o)
	}
	n := r.heap.ObjElemsLen(heap.Ref(o))
	switch {
	case i < n:
		r.storeElem(o, i, v)
		return true
	case i == n && flags&objHasSparseElements == 0:
		if flags&objElemsWatched != 0 {
			r.elemsBroken(o)
		}
		return r.objAppendElem(o, v)
	}

	if uint(i)-uint(n) > maxHoleRun || i >= r.heap.MaxElems() {
		return false
	}
	if r.objFlags(o)&objElemsWatched != 0 {
		r.elemsBroken(o)
	}
	store, err := r.heap.ObjEnsureElemsCap(heap.Ref(o), i+1)
	if err != nil {
		panic(err)
	}
	for k := n; k < i; k++ {
		*r.heap.ValueArraySlotPtr(store, k) = elemHole.HeapValue()
	}
	r.heap.ObjSetElemsLen(heap.Ref(o), i+1)
	r.heap.StoreElem(store, i, v.HeapValue())
	r.densify(o)
	return true
}

func (r *Runtime) objArrayLen(o Object) uint32 {
	n := r.heap.ObjElemsLen(heap.Ref(o))
	if r.objFlags(o)&objHasSparseElements != 0 {
		if al := r.objArrayLenRaw(o); al > n {
			return al
		}
	}
	return n
}

func (r *Runtime) objMarkSparse(o Object) {
	if r.objFlags(o)&objHasSparseElements == 0 {
		if r.objFlags(o)&objElemsWatched != 0 {
			r.elemsBroken(o)
		}
		if r.objClass(o) == ClassArray {
			r.objSetArrayLenRaw(o, r.heap.ObjElemsLen(heap.Ref(o)))
		}
		r.objAddFlags(o, objHasSparseElements)
	}
}

func (r *Runtime) objNoteArrayIndex(o Object, i uint32) {
	r.objMarkSparse(o)
	if i+1 > r.objArrayLenRaw(o) {
		r.objSetArrayLenRaw(o, i+1)
	}
}

func (r *Runtime) objSetArrayLen(o Object, n uint32) {
	h := r.head(o)
	if headFlags(h)&(objSharedElems|objHasSparseElements) == 0 && n < r.refs.ElemsLen(h) && r.refs.CutElems(h, n) {
		return
	}
	cur := r.heap.ObjElemsLen(heap.Ref(o))
	if r.objFlags(o)&objSharedElems != 0 {
		cur = min(cur, n)
		r.objOwnFirst(o, cur)
	}
	switch {
	case n < cur:
		r.heap.ObjSetElemsLen(heap.Ref(o), n)
		if r.objFlags(o)&objHasSparseElements != 0 {
			r.objSetArrayLenRaw(o, n)
		}
	case n > cur:
		if r.objFlags(o)&objElemsWatched != 0 {
			r.elemsBroken(o)
		}
		if holes := uint(n) - uint(cur); r.objFlags(o)&objHasSparseElements == 0 && holes <= max(maxHoleRun, uint(cur)) && n <= r.heap.MaxElems() {
			store, err := r.heap.ObjEnsureElemsCap(heap.Ref(o), n)
			if err != nil {
				panic(err)
			}
			for i := cur; i < n; i++ {
				*r.heap.ValueArraySlotPtr(store, i) = elemHole.HeapValue()
			}
			r.heap.ObjSetElemsLen(heap.Ref(o), n)
		} else {
			r.objMarkSparse(o)
			r.objSetArrayLenRaw(o, n)
		}
	default:
		if r.objFlags(o)&objHasSparseElements != 0 {
			r.objSetArrayLenRaw(o, n)
		}
	}
	if r.objFlags(o)&objHasSparseElements != 0 {
		for i, p := range r.objKeys(o) {
			if key := p.key; p.flags&propDeleted == 0 && key.IsIndex() && key.Index() >= n {
				h := r.head(o)
				r.objTombstone(o, h, r.headShape(h), int32(i))
			}
		}
		if h := r.head(o); r.headShape(h) != nil && r.headShape(h).mostlyDeleted(0) {
			r.objCompact(o, h, r.headShape(h), -1)
		}
	}
}

// ---------------------------------------------------------------------------
// Function objects
// ---------------------------------------------------------------------------

// funcData holds the internal slots that make an object callable.
//
// Most functions of a template differ in what they captured alone, which is in
// the object: they share one of these, the template's (sharedFunc), which
// nothing writes but what is the template's too. What gives a function of
// theirs a name, a prototype, a home object, a class's part or a root of its
// own gives it a copy first (ownFn).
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
	// planned records that planCall has decided about the function, and of a
	// built-in that it is the host's (NewFunction), which regHost calls.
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
	// shared says the functions of a template share it (sharedFunc).
	shared bool

	// extra is what only some functions have -- an arrow's surroundings, a
	// bound function's target, the scopes of one made inside a `with` body
	// or beside a direct eval -- or nil. Every built-in and most closures have
	// none, and are the smaller for it.
	extra *funcExtra
	// regCall is the register code a call of the function enters at once
	// (regDirect), or nil; see regPlan.
	regCall *regCode
}

// TracePayload traces every engine-heap reference and record owned by fd.
func (fd *funcData) TracePayload(v *heap.Visitor) {
	if fd == nil {
		return
	}
	traceClosure(fd.closure, v)
	v.VisitValue(fd.name.v.HeapValue())
	if fd.realm != nil && fd.realm.recordID != 0 {
		v.VisitRecord(heap.RecordRealm, fd.realm.recordID)
	}
	if fd.ctorRoot != nil && fd.ctorRoot.recordID != 0 {
		if asksShared(v) {
			askShared("funcData.ctorRoot", fd.ctorRoot)
		}
		v.VisitRecord(heap.RecordShape, fd.ctorRoot.recordID)
	}
	if c := fd.cls; c != nil {
		if c.home != 0 {
			v.VisitRef(heap.Ref(c.home))
		}
		if c.superCtor != 0 {
			v.VisitRef(heap.Ref(c.superCtor))
		}
	}
	if x := fd.extra; x != nil {
		if x.lexThisRef != nil && !(x.lexThisRef.listed && v.Remembering()) {
			v.VisitValue(x.lexThisRef.value.HeapValue())
		}
		if r := x.rare; r != nil {
			if r.lexEvalVars != 0 {
				v.VisitRef(heap.Ref(r.lexEvalVars))
			}
			for _, o := range r.lexWith {
				if o != 0 {
					v.VisitRef(heap.Ref(o))
				}
			}
			v.VisitValue(r.lexNewTarget.HeapValue())
			if r.boundTarget != 0 {
				v.VisitRef(heap.Ref(r.boundTarget))
			}
			v.VisitValue(r.boundThis.HeapValue())
			for _, a := range r.boundArgs {
				v.VisitValue(a.HeapValue())
			}
		}
	}
}

type funcClass struct {
	home      Object
	superCtor Object
}

func (fd *funcData) homeObject() Object {
	if c := fd.cls; c != nil {
		return c.home
	}
	return 0
}

func (fd *funcData) ctorShape() *shape { return fd.ctorRoot }

func (fd *funcData) superCtor() Object {
	if c := fd.cls; c != nil {
		return c.superCtor
	}
	return 0
}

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

func (fd *funcData) setHomeObject(o Object) {
	if o != 0 || fd.cls != nil {
		fd.classPart().home = o
	}
}

func (fd *funcData) setCtorShape(s *shape) { fd.ctorRoot = s }

func (fd *funcData) setSuperCtor(o Object) {
	if o != 0 || fd.cls != nil {
		fd.classPart().superCtor = o
	}
}

type funcExtra struct {
	// thisAt is where in an arrow the this it captured lies (arrowThis),
	// which native code reads there.
	thisAt     uint32
	lexThisRef *thisBinding
	rare       *funcRare
}

func (e *funcExtra) newTarget() Value {
	if r := e.rare; r != nil {
		return r.lexNewTarget
	}
	return Undefined
}

func (e *funcExtra) setNewTarget(v Value) {
	if v.IsUndefined() && e.rare == nil {
		return
	}
	if e.rare == nil {
		e.rare = &funcRare{}
	}
	e.rare.lexNewTarget = v
}

type funcRare struct {
	lexEvalVars  Object
	lexWith      []Object
	lexNewTarget Value
	boundTarget  Object
	boundThis    Value
	boundArgs    []Value
}

func (x *funcExtra) with() []Object {
	if x == nil || x.rare == nil {
		return nil
	}
	return x.rare.lexWith
}

func (x *funcExtra) evalVars() Object {
	if x == nil || x.rare == nil {
		return 0
	}
	return x.rare.lexEvalVars
}

//go:noinline
func (f *frame) captureScopes() *funcRare {
	if len(f.withScopes) == 0 && f.evalVars == 0 {
		return nil
	}
	if len(f.withScopes) == 1 && &f.withScopes[0] == &f.scope[0] {
		f.withScopes = []Object{f.scope[0]}
		f.scope[0] = 0
	}
	return &funcRare{lexWith: f.withScopes, lexEvalVars: f.evalVars}
}

type boundExtra struct {
	funcExtra
	r funcRare
}

type ctorKind uint8

const (
	ctorNone ctorKind = iota
	ctorBase
	ctorDerived
)

// NativeFunc is a function implemented in Go. args are its caller's, and nothing is
// written into them (internal/cmd/rootcheck, -args).
type NativeFunc func(rt *Runtime, this Value, args []Value) (Value, error)
