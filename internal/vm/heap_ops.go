package vm

import (
	"math"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Runtime-scoped operations for engine-heap-backed VM values (Symbol, BigInt,
// Accessor, Cell/upvalue, Object, and Value predicates that dereference
// engine-heap objects).

// --- Symbol operations ---

func (r *Runtime) newSymbol(desc string, has bool) Symbol {
	var descRef heap.Ref
	var flags uint16
	if has {
		flags |= heap.SymFlagHasDesc
		if desc != "" {
			descRef = heap.Ref(r.newString(desc))
		}
	}
	ref, err := r.heap.AllocSymbolDesc(descRef, flags, 0)
	if err != nil {
		return 0
	}
	return Symbol(ref)
}

func (r *Runtime) symbolDesc(s Symbol) string {
	if s == 0 {
		return ""
	}
	hdr := r.heap.SymbolHeader(heap.Ref(s))
	if hdr.Desc == heap.RefNull {
		return ""
	}
	return r.strGo(String(hdr.Desc))
}

func (r *Runtime) symbolHasDesc(s Symbol) bool {
	if s == 0 {
		return false
	}
	return r.heap.SymbolHeader(heap.Ref(s)).Aux16&heap.SymFlagHasDesc != 0
}

func (r *Runtime) symbolRegistered(s Symbol) bool {
	if s == 0 {
		return false
	}
	return r.heap.SymbolHeader(heap.Ref(s)).Aux16&heap.SymFlagRegistered != 0
}

func (r *Runtime) symbolSetRegistered(s Symbol) {
	if s == 0 {
		return
	}
	r.heap.SymbolHeader(heap.Ref(s)).Aux16 |= heap.SymFlagRegistered
}

func (r *Runtime) symbolString(s Symbol) string {
	return "Symbol(" + r.symbolDesc(s) + ")"
}

// SymbolString formats s as Symbol.prototype.toString does.
func (r *Runtime) SymbolString(s Symbol) string { return r.symbolString(s) }

// --- Accessor operations ---

func (r *Runtime) newAccessor(getter, setter Object) Value {
	ref, err := r.heap.AllocAccessor(heap.Ref(getter), heap.Ref(setter))
	if err != nil {
		return Undefined
	}
	return accessorValue(accessor(ref))
}

func (r *Runtime) accessorOf(v Value) (getter, setter Object, ok bool) {
	a := v.accessorPair()
	if a == 0 {
		return 0, 0, false
	}
	hdr := r.heap.AccessorHeader(heap.Ref(a))
	return Object(hdr.Getter), Object(hdr.Setter), true
}

func (r *Runtime) accessorGetter(a accessor) Object {
	if a == 0 {
		return 0
	}
	return Object(r.heap.AccessorHeader(heap.Ref(a)).Getter)
}

func (r *Runtime) accessorSetter(a accessor) Object {
	if a == 0 {
		return 0
	}
	return Object(r.heap.AccessorHeader(heap.Ref(a)).Setter)
}

func (r *Runtime) accessorSetGetter(a accessor, g Object) {
	hdr := r.heap.AccessorHeader(heap.Ref(a))
	r.heap.StoreRef(heap.Ref(a), &hdr.Getter, heap.Ref(g))
}

func (r *Runtime) accessorSetSetter(a accessor, s Object) {
	hdr := r.heap.AccessorHeader(heap.Ref(a))
	r.heap.StoreRef(heap.Ref(a), &hdr.Setter, heap.Ref(s))
}

// --- Upvalue / Cell operations ---

func (r *Runtime) newOpenUpval(slotIdx int) upvalue {
	ref, err := r.heap.AllocOpenCell(r.heapStack.SlotRef(uint32(slotIdx)))
	if err != nil {
		return 0
	}
	return upvalue(ref)
}

func (r *Runtime) newClosedUpval(v Value) upvalue {
	ref, err := r.heap.AllocCell(v.HeapValue())
	if err != nil {
		return 0
	}
	return upvalue(ref)
}

func (r *Runtime) getUpval(u upvalue) Value {
	return Value(*r.refs.CellValue(heap.Ref(u)))
}

// upvalAt is the function o's captured binding i, for its own code: unlike
// captures it asks neither whether o is a function nor how many it has.
func (r *Runtime) upvalAt(o Object, i uint32) upvalue {
	return upvalue(r.refs.Capture(heap.Ref(o), i))
}

func (r *Runtime) upvalIsOpen(u upvalue) bool {
	return u != 0 && r.heap.CellHeader(heap.Ref(u)).Aux16&heap.CellOpen != 0
}

func (r *Runtime) upvalPointsToSlot(u upvalue, slotIdx int) bool {
	ch := r.heap.CellHeader(heap.Ref(u))
	return ch.Aux16&heap.CellOpen != 0 && heap.Ref(ch.Aux32) == r.heapStack.SlotRef(uint32(slotIdx))
}

func (r *Runtime) upvalSlotPtr(u upvalue) *Value {
	if u == 0 {
		return nil
	}
	ch := r.heap.CellHeader(heap.Ref(u))
	if ch.Aux16&heap.CellOpen != 0 {
		return (*Value)(r.heap.Ptr(heap.Ref(ch.Aux32)))
	}
	return (*Value)(unsafe.Pointer(&ch.Value))
}

func (r *Runtime) stackSlotIndex(p *Value) (int, bool) {
	if r.heapStack == nil || p == nil {
		return 0, false
	}
	base := uintptr(r.heapStack.BasePtr())
	addr := uintptr(unsafe.Pointer(p))
	capBytes := uintptr(r.heapStack.Cap()) * heap.ValueSize
	if addr >= base && addr < base+capBytes {
		return int((addr - base) / heap.ValueSize), true
	}
	return 0, false
}

// --- Value heap-inspecting operations ---

// StrictEquals reports whether a === b in r (nil-safe for primitive values).
func (r *Runtime) StrictEquals(a, b Value) bool {
	if a.IsString() && b.IsString() {
		return r.strEquals(a.stringUnsafe(), b.stringUnsafe())
	}
	if a.isHeapBig() && b.isHeapBig() {
		return r.bigIntCmp(a.heapBigInt(), b.heapBigInt()) == 0
	}
	return a.StrictEquals(b)
}

// SameValueZero reports whether SameValueZero(a, b) holds in r.
func (r *Runtime) SameValueZero(a, b Value) bool {
	if a.IsString() && b.IsString() {
		return r.strEquals(a.stringUnsafe(), b.stringUnsafe())
	}
	if a.isHeapBig() && b.isHeapBig() {
		return r.bigIntCmp(a.heapBigInt(), b.heapBigInt()) == 0
	}
	return a.SameValueZero(b)
}

// SameValue reports whether Object.is(a, b) holds in r.
func (r *Runtime) SameValue(a, b Value) bool {
	if a.IsString() && b.IsString() {
		return r.strEquals(a.stringUnsafe(), b.stringUnsafe())
	}
	if a.isHeapBig() && b.isHeapBig() {
		return r.bigIntCmp(a.heapBigInt(), b.heapBigInt()) == 0
	}
	return a.SameValue(b)
}

// Truthy reports ToBoolean(v) in r (nil-safe for primitive values). A
// boolean, which is what a comparison and most callbacks give, is answered in
// the caller (TestIntendedInlining).
func (r *Runtime) Truthy(v Value) bool {
	if v == True || v == False {
		return v == True
	}
	return r.truthyOther(v)
}

func (r *Runtime) truthyOther(v Value) bool {
	if v.IsObject() {
		if r == nil || r.heap == nil || r.heapClosed {
			return true
		}
		return r.objFlags(v.object())&objHTMLDDA == 0
	}
	return v.Truthy()
}

// TypeOf returns the typeof string of v in r.
func (r *Runtime) TypeOf(v Value) string {
	if v.IsObject() {
		if r == nil || r.heap == nil || r.heapClosed {
			return "object"
		}
		o := v.object()
		if r.objFlags(o)&objHTMLDDA != 0 {
			return "undefined"
		}
		if r.objIsCallable(o) {
			return "function"
		}
		return "object"
	}
	return v.TypeOf()
}

// ValueBigIntText formats a BigInt Value in decimal for external hosts.
func (r *Runtime) ValueBigIntText(v Value) string { return r.bigValText(v, 10) }

// --- BigInt operations ---

func (r *Runtime) valueBigInt(v Value) BigInt {
	if v.isShortBig() {
		return r.newBigInt(v.int64Big())
	}
	if v.isHeapBig() {
		return v.heapBigInt()
	}
	return 0
}

// --- Object operations backed directly on r.heap ---

// An object's header is where it is as long as the object lives, and most of
// what is asked of the object is asked of it. Whatever asks an object more
// than one thing on a hot path finds the header once (head), and the layout
// (headShape) once for as long as nothing gives the object another, and asks
// the functions below, which take them: those that take the object find them
// again at each call.

// head is the header of o, an object.
func (r *Runtime) head(o Object) *heap.ObjectHeader { return r.refs.Object(heap.Ref(o)) }

func headClass(h *heap.ObjectHeader) Class    { return Class(h.Kind) }
func headFlags(h *heap.ObjectHeader) objFlags { return objFlags(h.Aux16) }

// headShape is the layout of h's object, or nil (objShape).
func (r *Runtime) headShape(h *heap.ObjectHeader) *shape { return r.shapeByID(h.Aux32) }

// headVal is the value of the property at i in the table of h's object.
func (r *Runtime) headVal(h *heap.ObjectHeader, i int32) Value {
	return *(*Value)(unsafe.Add(r.refs.Ptr(h.Vals), uintptr(i)*heap.ValueSize))
}

// headElems is the elements of h's object (objElems). It and objElems name no
// helper they can do without: objElems is inlined, near the most Go inlines.
func (r *Runtime) headElems(h *heap.ObjectHeader) []Value {
	if objFlags(h.Aux16)&objHasExt == 0 {
		return nil
	}
	w := r.refs.ElemsWords(h)
	return *(*[]Value)(unsafe.Pointer(&w))
}

// headSlot is where headVal's value lies: h's object's until its table is
// another.
func (r *Runtime) headSlot(h *heap.ObjectHeader, i int32) *Value {
	return (*Value)(unsafe.Add(r.refs.Ptr(h.Vals), uintptr(i)*heap.ValueSize))
}

// headKeys is the keys of h's object, of the layout s (objKeys).
func (r *Runtime) headKeys(h *heap.ObjectHeader, s *shape) []propKey {
	if s == nil {
		return nil
	}
	return s.keys[:r.refs.PropsLen(h)]
}

// headFind is where in the table of h's object the property key is, or -1.
func (r *Runtime) headFind(h *heap.ObjectHeader, key Atom) int32 {
	return r.headShape(h).find(int(r.refs.PropsLen(h)), key)
}

// headProto is the prototype of h's object, of the layout s (objProto).
func (r *Runtime) headProto(h *heap.ObjectHeader, s *shape) Object {
	if s == nil {
		return 0
	}
	if headFlags(h)&objPolyProto != 0 {
		return r.headVal(h, 0).Object()
	}
	return s.proto
}

// unindexed reports whether h's object, of the layout s, has neither an
// element nor a key of its table that is an index.
func (r *Runtime) unindexed(h *heap.ObjectHeader, s *shape) bool {
	return (headFlags(h)&objHasExt == 0 || r.refs.ElemsLen(h) == 0) && r.unindexedTable(h, s)
}

// arrayUnindexed reports whether neither the table of h's object, an array,
// nor anything up its chain has an index or an element. An append to an array
// of a class's asks it each time, by way of the class's prototype.
func (r *Runtime) arrayUnindexed(h *heap.ObjectHeader) bool {
	for {
		s := r.headShape(h)
		if s == nil {
			return true // no key, and no prototype (headProto)
		}
		// unindexedTable, in line, of an object with no record.
		if h.Valn != 0 && s.marks&(shapeKeysRead|shapeIndexKey) != shapeKeysRead {
			if x := s.index; x != nil {
				if x.indexKeys {
					return false
				}
			} else {
				for i := range s.keys[:r.refs.PropsLen(h)] {
					if s.keys[i].key.IsIndex() {
						return false
					}
				}
				if !s.unique && !s.loose {
					s.marks |= shapeKeysRead // as readIndexKeys has it
				}
			}
		}
		o := r.headProto(h, s)
		if o == 0 {
			return true
		}
		h = r.head(o)
		if headFlags(h)&objElemsWatched != 0 {
			return true // nor has what is above it (elemsWatch)
		}
		if !r.bareChainObject(h) {
			return false
		}
	}
}

// bareChainObject reports whether h's object, one of a chain, is an ordinary
// object or an array with no element and no record of index keys.
func (r *Runtime) bareChainObject(h *heap.ObjectHeader) bool {
	f, cls := headFlags(h), headClass(h)
	return (cls == ClassObject || cls == ClassArray) && f&objElemRecord == 0 && (f&objHasExt == 0 || r.refs.ElemsLen(h) == 0)
}

// unindexedTable reports whether h's object, of the layout s, has no key of
// its table that is an index, nor a record of them (noIndexKeys).
func (r *Runtime) unindexedTable(h *heap.ObjectHeader, s *shape) bool {
	if headFlags(h)&objElemRecord != 0 {
		return false
	}
	if s == nil {
		return true
	}
	if x := s.index; x != nil {
		return !x.indexKeys
	}
	return r.unindexedKeys(h, s)
}

// unindexedKeys reports whether no key of the table of h's object, of the
// layout s, is an index.
//
//go:noinline
func (r *Runtime) unindexedKeys(h *heap.ObjectHeader, s *shape) bool {
	for _, k := range r.headKeys(h, s) {
		if k.key.IsIndex() {
			return false
		}
	}
	return true
}

func (r *Runtime) objClass(o Object) Class {
	if o == 0 {
		return ClassObject
	}
	return Class(r.refs.Object(heap.Ref(o)).Kind)
}

func (r *Runtime) objFlags(o Object) objFlags {
	if o == 0 {
		return 0
	}
	return objFlags(r.refs.Object(heap.Ref(o)).Aux16)
}

func (r *Runtime) objAddFlags(o Object, f objFlags) {
	r.heap.ObjectHeader(heap.Ref(o)).Aux16 |= uint16(f)
}

func (r *Runtime) objClearFlags(o Object, f objFlags) {
	r.heap.ObjectHeader(heap.Ref(o)).Aux16 &^= uint16(f)
}

// objShape is the layout of o, or nil. It is asked for once by whoever needs
// it more than once: a load of o's header, of the table of layouts and of the
// table's entry.
func (r *Runtime) objShape(o Object) *shape {
	if o == 0 {
		return nil
	}
	return r.shapeByID(r.refs.Object(heap.Ref(o)).Aux32)
}

func (r *Runtime) objSetShape(o Object, s *shape) {
	h := r.head(o)
	h.Aux32 = r.layoutNumber(s)
	r.layoutTold(o, h)
}

// keyTold tells the collector of s, a layout about to be given a key in place,
// or another layout or an object that it keeps: a mark that has been at s would
// not see the key's name, that layout or that object again.
func (r *Runtime) keyTold(s *shape) {
	if s.recordID != 0 {
		r.heap.TouchRecord(heap.RecordShape, s.recordID)
	}
}

// layoutTold runs the barrier of a layout just stored in h, the header of o,
// whatever value came with it: a mark finds a layout by the objects of it
// alone, and may have been at o already (docs/engine-heap-design.md, "Records").
func (r *Runtime) layoutTold(o Object, h *heap.ObjectHeader) {
	if h.Flags&heap.FlagLogged == 0 {
		r.heap.RememberOwner(heap.Ref(o))
	}
}

// layoutNumber is what the header of an object of layout s has for it: its
// number, or heap.NoLayout where s is nil.
func (r *Runtime) layoutNumber(s *shape) uint32 {
	if s != nil && s.recordID != 0 {
		return s.recordID
	}
	return r.layoutNumbered(s)
}

// layoutNumbered is layoutNumber of a layout without a number, or of nil: a
// call, by which layoutNumber is none.
//
//go:noinline
func (r *Runtime) layoutNumbered(s *shape) uint32 {
	if id := r.ensureShapeRecord(s); id != 0 {
		return id
	}
	return heap.NoLayout
}

func (r *Runtime) objValn(o Object) uint32 {
	if o == 0 || o == absentHolder {
		return 0
	}
	return r.refs.PropsLen(r.refs.Object(heap.Ref(o)))
}

func (r *Runtime) objValc(o Object) uint32 {
	if o == 0 || o == absentHolder {
		return 0
	}
	return r.heap.ObjValsCap(heap.Ref(o))
}

func (r *Runtime) objVals(o Object) []Value {
	if o == 0 || o == absentHolder {
		return nil
	}
	return valuesOf(r.refs.Props(r.head(o)))
}

// valuesOf is s, values of the heap's, as the VM's.
func valuesOf(s []heap.Value) []Value {
	return *(*[]Value)(unsafe.Pointer(&s))
}

// heapValues is s, values of the VM's, as the heap's.
func heapValues(s []Value) []heap.Value {
	return *(*[]heap.Value)(unsafe.Pointer(&s))
}

func (r *Runtime) objValAt(o Object, i int) Value {
	if o == absentHolder {
		return Undefined
	}
	return *(*Value)(unsafe.Add(r.refs.Ptr(r.refs.Object(heap.Ref(o)).Vals), uintptr(i)*heap.ValueSize))
}

func (r *Runtime) objSetValn(o Object, n uint32) {
	r.heap.ObjSetValn(heap.Ref(o), n)
}

func (r *Runtime) objAppendVal(o Object, v Value) {
	_, _ = r.heap.ObjAppendProp(heap.Ref(o), v.HeapValue())
}

func (r *Runtime) objInsertVal(o Object, pos int, v Value) {
	_ = r.heap.ObjInsertProp(heap.Ref(o), uint32(pos), v.HeapValue())
}

func (r *Runtime) objReserveProps(o Object, needCap int) {
	r.reserveProps(o, needCap)
}

// objElems is the elements of o, which its storage has more room for
// (objElemsRoom).
func (r *Runtime) objElems(o Object) []Value {
	if o == 0 {
		return nil
	}
	return r.headElems(r.refs.Object(heap.Ref(o)))
}

// objElemsRoom is objElems of the capacity of o's storage.
func (r *Runtime) objElemsRoom(o Object) []Value {
	if o == 0 {
		return nil
	}
	h := r.head(o)
	if headFlags(h)&objHasExt == 0 {
		return nil
	}
	return valuesOf(r.refs.ElemsRoom(h))
}

func (r *Runtime) objSetElemsSlice(o Object, vals []Value) {
	if len(vals) == 0 {
		r.heap.ObjSetElems(heap.Ref(o), heap.RefNull)
		r.objClearFlags(o, objSharedElems)
		return
	}
	store, err := r.heap.AllocValueArray(heap.KindValueArray, roomFor(len(vals)))
	if err != nil {
		panic(err)
	}
	dst := unsafe.Slice((*Value)(unsafe.Add(r.heap.Ptr(store), heap.ValueArrayHdrSize)), len(vals))
	copy(dst, vals)
	r.heap.ValueArrayHeader(store).InitLen = uint32(len(vals))
	r.heap.ObjSetElems(heap.Ref(o), store)
	r.objClearFlags(o, objSharedElems)
}

func (r *Runtime) objData(o Object) any {
	if o == 0 {
		return nil
	}
	h := r.head(o)
	if !h.HasExtern() && h.Kind != heap.KindFunction {
		// A function's may be its template's, which no flag of its says.
		return nil
	}
	return r.refs.Payload(h)
}

// headTyped is the view of the object of the header h, or nil where it is no
// typed array.
func (r *Runtime) headTyped(h *heap.ObjectHeader) *typedArrayData {
	if headClass(h) != ClassTypedArray {
		return nil
	}
	t, _ := r.refs.Payload(h).(*typedArrayData)
	return t
}

func (r *Runtime) objSetData(o Object, d any) {
	if r.objFlags(o)&objHasData == 0 {
		panic("vm: internal slots given an object with no room for them")
	}
	switch p := d.(type) {
	case *jsMap:
		p.owner = o
	case *promiseData:
		p.owner = o
	case *iterHelperData:
		p.owner = o
	case *combinatorState:
		p.owner = o
	case *fromAsyncState:
		p.owner = o
	case *disposableStackData:
		p.owner = o
	}
	r.heap.ObjSetExtern(heap.Ref(o), d, payloadSize(d))
}

// newObjWith is newObjExt and objSetData in one, for the state d that a
// built-in gives an object as it makes it: a pointer to size bytes, the size of
// what it points to, all that d keeps on Go's heap. A field of d's that names
// its object is the caller's to write.
func (r *Runtime) newObjWith(proto Object, class Class, flags objFlags, d any, size uintptr) Object {
	return r.newShapedWith(r.layoutNumber(r.rootFor(class, proto)), class, flags, d, size, uint64(size))
}

// newBufferOf is an ArrayBuffer of the prototype proto and the data d, new.
func (r *Runtime) newBufferOf(proto Object, d *arrayBufferData) Object {
	return r.newShapedWith(r.layoutNumber(r.rootFor(ClassArrayBuffer, proto)), ClassArrayBuffer, objExtensible, d, unsafe.Sizeof(*d), payloadSize(d))
}

// newViewOf is a typed array of the prototype proto and the data t, new, its
// view of the buffer made (cacheView): the one way to make one (newObjExt), so
// that every typed array has the view native code reads (heap.View).
func (r *Runtime) newViewOf(proto Object, t *typedArrayData) Object {
	o := r.newObjWith(proto, ClassTypedArray, objExtensible, r.cacheView(proto, t), unsafe.Sizeof(*t))
	r.writeView(o, t)
	return o
}

// newStateWith is newObjWith for an object of no prototype, which has no layout.
func (r *Runtime) newStateWith(class Class, flags objFlags, d any, size uintptr) Object {
	return r.newShapedWith(heap.NoLayout, class, flags, d, size, uint64(size))
}

func (r *Runtime) newShapedWith(shapeID uint32, class Class, flags objFlags, d any, size uintptr, charge uint64) Object {
	ref := r.heap.AllocWithExtern(heap.Kind(class), shapeID, uint16(flags|objHasExt|objHasData), d, size, charge)
	if ref == heap.RefNull {
		panic("vm: internal slots given an object with no room for them") // as objSetData
	}
	return Object(ref)
}

func (r *Runtime) objFn(o Object) *funcData {
	if o == 0 {
		return nil
	}
	h := r.head(o)
	if headClass(h) != ClassFunction {
		return nil
	}
	fd, _ := r.refs.Payload(h).(*funcData)
	return fd
}

func (r *Runtime) objRegExpData(o Object) *regexpData {
	if o == 0 {
		return nil
	}
	h := r.head(o)
	if headClass(h) != ClassRegExp {
		return nil
	}
	d, _ := r.refs.Payload(h).(*regexpData)
	return d
}

func (r *Runtime) objIsCallable(o Object) bool {
	if o == 0 {
		return false
	}
	switch r.objClass(o) {
	case ClassFunction:
		return true
	case ClassProxy:
		p, ok := r.objData(o).(*proxyData)
		return ok && p.callable
	}
	return false
}

func (r *Runtime) objIsArray(o Object) bool {
	return o != 0 && r.objClass(o) == ClassArray
}

// standsForArray reports whether o is an array, or a proxy of one, revoked or not.
func (r *Runtime) standsForArray(o Object) bool {
	for p := r.proxyOf(o); p != nil; p = r.proxyOf(o) {
		o = p.target
	}
	return r.objIsArray(o)
}

func (r *Runtime) objIsExtensible(o Object) bool {
	return o != 0 && r.objFlags(o)&objExtensible != 0
}

func (r *Runtime) objHasRecord(o Object) bool {
	return o != 0 && r.objFlags(o)&objElemRecord != 0
}

func (r *Runtime) objNoIndexKeys(o Object) bool {
	return r.noIndexKeys(o)
}

func (r *Runtime) objCacheShape(o Object) *shape {
	return r.cacheShape(o)
}

func (r *Runtime) MarkHTMLDDA(o Object) {
	if o != 0 {
		r.objAddFlags(o, objHTMLDDA)
	}
}

func (r *Runtime) ObjProto(o Object) Object {
	return r.objProto(o)
}

// ObjClass returns the Class of engine-heap object o.
func (r *Runtime) ObjClass(o Object) Class {
	return r.objClass(o)
}

// ElementCount is how many elements an array's own storage has, holes with them.
func (r *Runtime) ElementCount(o Object) int { return len(r.objElems(o)) }

// ElementAt is the i-th element of an array's own storage, as it is now, and false for
// a hole and past the end. Who reads several, and runs script or makes something of
// the engine's between them, asks for each, and has no slice of the storage.
func (r *Runtime) ElementAt(o Object, i int) (Value, bool) {
	if e := r.objElems(o); uint(i) < uint(len(e)) && !IsHole(e[i]) {
		return e[i], true
	}
	return Undefined, false
}

// IsCallable is for a host that may not have the runtime (BeginUse): but for a proxy's
// payload it reads an object's kind alone, which no collection writes.
func (r *Runtime) IsCallable(v Value) bool {
	if !v.IsObject() {
		return false
	}
	if r.objClass(v.object()) == ClassProxy {
		r.BeginUse()
		defer r.EndUse()
	}
	return r.objIsCallable(v.object())
}

func (r *Runtime) isCallable(v Value) bool {
	return v.IsObject() && r.objIsCallable(v.object())
}

// IsArray reports whether v is an array, or a proxy of one, for a host that may not have
// the runtime, as IsCallable.
func (r *Runtime) IsArray(v Value) bool {
	if !v.IsObject() {
		return false
	}
	if r.objClass(v.object()) != ClassProxy {
		return r.objIsArray(v.object())
	}
	r.BeginUse()
	defer r.EndUse()
	return r.standsForArray(v.object())
}

func (r *Runtime) objArrayLenRaw(o Object) uint32 {
	return r.heap.ArrayHeader(heap.Ref(o)).ArrayLen
}

func (r *Runtime) objSetArrayLenRaw(o Object, n uint32) {
	r.heap.ArrayHeader(heap.Ref(o)).ArrayLen = n
}

func (r *Runtime) objDensifyAt(o Object) uint32 {
	return r.heap.ArrayHeader(heap.Ref(o)).DensifyAt
}

func (r *Runtime) objSetDensifyAt(o Object, n uint32) {
	r.heap.ArrayHeader(heap.Ref(o)).DensifyAt = n
}

// templateOf returns the *closure template for a template Value constant.
func (r *Runtime) templateOf(v Value) *closure {
	id := v.templateID()
	if id == 0 {
		return nil
	}
	return r.templateClosureByID(id)
}

// newTemplateValue registers template closure cl in r.templateTable and
// returns its 8-byte RecordTemplate Value.
func (r *Runtime) newTemplateValue(cl *closure) Value {
	id := r.registerTemplateClosure(cl)
	return templateValueID(id)
}

func (r *Runtime) newRegisteredSymbol(desc string) Symbol {
	s := r.newSymbol(desc, true)
	r.symbolSetRegistered(s)
	return s
}

func (r *Runtime) newOpenUpvalPtr(slot *Value) upvalue {
	lo := uintptr(unsafe.Pointer(&r.stack[0]))
	idx := int((uintptr(unsafe.Pointer(slot)) - lo) / unsafe.Sizeof(Value(0)))
	return r.newOpenUpval(idx)
}

func (r *Runtime) upvalRead(u upvalue) Value {
	return r.getUpval(u)
}

func (r *Runtime) objSetElems(o Object, elems []Value) {
	if len(elems) == 0 {
		r.heap.ObjSetElems(heap.Ref(o), heap.RefNull)
		r.objClearFlags(o, objSharedElems)
		return
	}
	store, err := r.heap.AllocValueArray(heap.KindValueArray, roomFor(len(elems)))
	if err != nil {
		panic(err)
	}
	r.heap.ObjSetElems(heap.Ref(o), store)
	r.heap.ObjSetElemsLen(heap.Ref(o), uint32(len(elems)))
	for i, v := range elems {
		r.storeElem(o, uint32(i), v)
	}
	r.objClearFlags(o, objSharedElems)
}

func (r *Runtime) objSetElemsLen(o Object, n int) {
	if store := r.heap.ObjElemsStore(heap.Ref(o)); store != heap.RefNull && r.heap.ValueArrayHeader(store).IsShared() {
		if n == 0 {
			r.heap.ObjSetElems(heap.Ref(o), heap.RefNull)
			r.objClearFlags(o, objSharedElems)
			return
		}
		r.objOwnFirst(o, uint32(n))
	}
	r.heap.ObjSetElemsLen(heap.Ref(o), uint32(n))
}

// roomFor is n, the values a storage is asked for, as the heap is: one past what it
// counts is as much more than a storage holds as the most it counts is.
func roomFor(n int) uint32 { return uint32(min(uint64(n), math.MaxUint32)) }

// objEnsureElemsCap gives o room for as many elements, which fit (elemsFit).
func (r *Runtime) objEnsureElemsCap(o Object, capNeeded int) {
	if store := r.heap.ObjElemsStore(heap.Ref(o)); store != heap.RefNull && r.heap.ValueArrayHeader(store).IsShared() {
		r.objOwnElems(o)
	}
	if _, err := r.heap.ObjEnsureElemsCap(heap.Ref(o), roomFor(capNeeded)); err != nil {
		panic(err)
	}
}

func (r *Runtime) objShapeIndex(o Object) *propIndex {
	if s := r.objShape(o); s != nil {
		return s.index
	}
	return nil
}

func (r *Runtime) objRecWord(o Object) (uint64, []Value, bool) {
	ref, idx := r.recordRefOf(o)
	if idx < 0 || !r.isRecordWordRef(ref) {
		return 0, nil, false
	}
	return r.heap.RecordWordHeader(ref).Mask, r.recordWordVals(ref), true
}

func (r *Runtime) objOrdElems(o Object) *ordElems {
	ref, idx := r.recordRefOf(o)
	if idx < 0 || ref == heap.RefNull || r.isRecordWordRef(ref) {
		return nil
	}
	return r.ordElemsOfRef(ref)
}

func (r *Runtime) objRecHas(o Object, i uint32) bool {
	return r.recHas(o, i)
}

func (r *Runtime) objArrayLength(o Object) uint32 {
	return r.objArrayLen(o)
}

func (r *Runtime) objAppendTransition(o Object, v Value, next *shape) {
	r.appendTransition(o, v, next)
}

func (r *Runtime) objLayoutChanged(o Object) {
	r.layoutChanged(o)
}

func (r *Runtime) objNoteApart(o Object, why apartWhy) {
	r.noteApart(o, why)
}

func (r *Runtime) objWritten(o Object, i int32, v Value) {
	r.written(o, i, v)
}

// textBytes is s's bytes where they lie, to be read.
func textBytes(s string) []byte { return unsafe.Slice(unsafe.StringData(s), len(s)) }
