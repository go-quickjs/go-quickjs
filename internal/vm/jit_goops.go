//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math/bits"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
)

// jitOpPlain makes an operation Go makes for native code (abi.GoCallOp,
// the lowering's GoOperands) without a frame, where that runs no script
// and throws nothing (jitOpFrameless), as V8's CloneObject and
// CopyDataProperties builtins take their fast paths: it writes the result
// to the call's keep cell and reports whether it made it. What it does not
// make it leaves as it was, for jitGoCall to make with the code's frame.
func (r *Runtime) jitOpPlain(ctx *abi.Context) bool {
	// The instruction as the call's word has it, its opcode and its A
	// (jitGoCallInstr): the code's closure and its bytecode, three loads
	// one after another, are read only for what needs them.
	in, n := jitGoCallInstr(ctx.GoOp)
	if n > abi.MaxGoArgs || n != jitcompile.GoOperands(in.Op, in.A) {
		return false
	}
	if in.Op == bytecode.OpTemplateObject {
		// Of the code's closure's templates, which register code's call
		// does not name.
		return false
	}
	var argBuf [abi.MaxGoArgs]Value
	args := jitGoArgsInto(ctx, argBuf[:], 0, n)
	v, ok := r.jitOpFrameless(nil, in, args)
	if !ok {
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitOpFrameless is in's result, of its operands args, where making it
// runs no script and throws nothing, as the interpreter makes it: object
// spread and rest of what has no getter and is no proxy (jitCopyPlain), of
// keys that are primitives; array spread of a dense array that iterates as
// Array.prototype does; an element appended; a literal's __proto__; a key
// that is a primitive, converted, or defined on an ordinary object; a
// tagged template's strings. It reports false for the rest, having
// changed nothing.
func (r *Runtime) jitOpFrameless(cl *closure, in jitInstr, args []Value) (Value, bool) {
	if r.meter != nil {
		// What they allocate is charged to the memory limit, which may
		// throw.
		return Undefined, false
	}
	switch in.Op {
	case bytecode.OpCopyDataProps:
		target, src := args[0], args[1]
		if !target.IsObject() || src.IsNullish() {
			return target, true
		}
		t := target.Object()
		if r.objClass(t) != ClassObject {
			return Undefined, false
		}
		if !src.IsObject() {
			// A string's characters, in t's record of its indices, or
			// nothing.
			if r.jitGrowBreaks(t, 1) {
				return Undefined, false
			}
			return target, r.copyDataProps(t, src) == nil
		}
		o := src.Object()
		if r.jitCopyFast(t, o) {
			return target, true
		}
		if !r.jitCopyPlain(o) || r.jitGrowBreaks(t, int(r.objValn(o))+1) {
			return Undefined, false
		}
		from, n := r.objShape(t), int(r.objValn(t))
		// Nothing such a copy does throws; were it to, the properties it
		// defined are defined again, the same, with the frame.
		if r.copyDataProps(t, src) != nil {
			return target, false
		}
		r.jitCopyLearn(t, o, from, n)
		return target, true
	case bytecode.OpArraySpread, bytecode.OpSpreadIter:
		target, src := args[0], args[1]
		els, ok := r.jitDenseElems(src)
		if !ok {
			return Undefined, false
		}
		if target.IsObject() {
			t := target.Object()
			for _, el := range els {
				if !r.objAppendElem(t, el) { // elems: t is a literal in the making, which no script has, and so not src
					return Undefined, false
				}
			}
		}
		return target, true
	case bytecode.OpArrayPush:
		if arr := args[0]; arr.IsObject() {
			v := args[1]
			if v.IsUninitialized() {
				v = elemHole
			}
			if !r.objAppendElem(arr.Object(), v) {
				return Undefined, false
			}
		}
		return args[0], true
	case bytecode.OpSetProtoOf:
		obj, val := args[0], args[1]
		if obj.IsObject() {
			o := obj.Object()
			if r.objClass(o) == ClassObject && (r.objValc(o) == 0 || r.objFlags(o)&objInlineProps == 0) {
				// Its table apart, now or as the prototype goes in it, at a
				// layout that is not asked here (jitAddApart).
				return Undefined, false
			}
			switch {
			case val.IsObject():
				r.objSetProto(o, val.Object())
			case val.IsNull():
				r.objSetProto(o, 0)
			}
		}
		return obj, true
	case bytecode.OpObjectRest:
		src, excluded := args[0], args[1:] // gcroot: the caller has them
		if src.IsObject() && !r.jitCopyPlain(src.Object()) {
			return Undefined, false
		}
		for _, k := range excluded {
			if k.IsObject() {
				return Undefined, false
			}
		}
		if src.IsObject() {
			o := src.Object()
			if out := r.jitRestPooled(o, excluded); out != 0 {
				return Obj(out), true
			}
			if int(r.objValn(o)) <= maxSlack && !r.objHasRecord(o) {
				// No more names than an object's own allocation is made for.
				if out, ok := r.restShaped(o, excluded); ok {
					return Obj(out), true
				}
			}
			if jitApartBreaks(r.rootFor(ClassObject, r.proto.object)) {
				// More, a record, or one key after another: values apart, at
				// a layout code may rely on (jitAddApart).
				return Undefined, false
			}
		}
		v, err := r.objectRest(src, excluded)
		return v, err == nil
	case bytecode.OpCallSpread:
		// A leaf's call, Math.max(...a): applied as the interpreter applies it
		// without a frame (jitPlainCall), its arguments the array's
		// elements, where its check passes; any other call is the
		// frame's.
		this, callee, list := args[0], args[1], args[2]
		if !callee.IsObject() || !list.IsObject() {
			return Undefined, false
		}
		fd := r.objFn(callee.Object())
		if fd == nil || !jitLeafOp(fd.elemOp) || fd.realm != nil && fd.realm != r.Realm {
			return Undefined, false
		}
		a := list.Object()
		if r.objClass(a) != ClassArray || r.objFlags(a)&objHasSparseElements != 0 {
			return Undefined, false
		}
		return r.jitLeafApply(fd, this, r.objElems(a)) // elems: a leaf runs no script, and push has all of them before it lets its old storage go
	case bytecode.OpTemplateObject:
		return Obj(r.templateObject(cl.fn, int(in.A))), true
	case bytecode.OpDefineIndex:
		obj, key, val := args[0], args[1], args[2]
		if key.IsObject() {
			return Undefined, false
		}
		if !obj.IsObject() {
			return obj, true
		}
		o := obj.Object()
		cls := r.objClass(o)
		if cls != ClassObject && cls != ClassFunction || r.jitBreaksCode(o) {
			// Or of an object code depends on the layout of -- a class's
			// field defined on the object its base's constructor returned
			// -- which Go's call with a frame defines (jitBreaksCode).
			return Undefined, false
		}
		k, err := r.toPropertyKey(key)
		if err != nil {
			return Undefined, false
		}
		flags := memberFlags(in.A)
		if cls == ClassObject && r.objFlags(o)&objExtensible != 0 && o != r.global {
			// An ordinary object's, as a literal's: CreateDataProperty of a
			// key it has not, or has as a property it may redefine, defines
			// it as defineOwnProp does (defineProperty's installProperty).
			if i := r.objFindOwn(o, k); (i < 0 || r.objShape(o).keys[i].flags&propConfigurable != 0) && !r.jitGrowBreaks(o, 1) {
				return obj, r.defineOwnProp(o, k, val, flags) == nil
			}
		}
		if cls == ClassObject && r.jitGrowBreaks(o, 1) {
			return Undefined, false
		}
		ok, err := r.defineProperty(o, k, &propDesc{
			value: val, hasValue: true,
			writable: flags&propWritable != 0, hasWritable: true,
			enumerable: flags&propEnumerable != 0, hasEnumerable: true,
			configurable: flags&propConfigurable != 0, hasConfigurable: true,
		})
		// One it refused changed nothing: Go throws its TypeError with the
		// frame.
		return obj, ok && err == nil
	case bytecode.OpDefineField:
		// A literal's field, as define_field defines it: along the
		// object's transition, or as any own property, which runs nothing
		// on an ordinary extensible object.
		obj, val := args[0], args[1]
		if !obj.IsObject() {
			return obj, true
		}
		o := obj.Object()
		if r.objClass(o) != ClassObject || r.objFlags(o)&objExtensible == 0 {
			return Undefined, false
		}
		// The key's atom, which the call's word has in place of its name's
		// index (the VM's NativeCalls).
		key := Atom(in.A)
		if e := (shapeEdge{key, propDefault}); key.IsIndex() && r.jitGrowBreaks(o, 1) || !key.IsIndex() && r.jitAddApart(o, e) {
			return Undefined, false
		}
		if !key.IsIndex() {
			// An index is the record's (ordelems.go), which defineOwnProp
			// gives it.
			if next := r.objTransition(o, key, propDefault); next != nil {
				r.appendTransition(o, val, markProgram(next))
				return obj, true
			}
		}
		ok := r.defineOwnProp(o, key, val, propDefault) == nil
		markProgram(r.objShape(o))
		return obj, ok
	case bytecode.OpToPropertyKey:
		v := args[0]
		if v.IsString() || v.IsSymbol() {
			return v, true
		}
		if v.IsObject() {
			return Undefined, false
		}
		k, err := r.toPropertyKey(v)
		if err != nil {
			return Undefined, false
		}
		return r.keyToValue(k), true
	}
	return Undefined, false
}

// jitDenseElems is plainDenseElems: an array's elements where reading them
// is spreading it, as its iteration would -- an array of no hole whose
// iteration is Array.prototype's -- told, for an array of the realm's
// prototype with no property of its own, by the validity of the chains of
// Array.prototype and %ArrayIteratorPrototype% and the two methods' values
// there, as V8's code checks its ArrayIteratorProtector, rather than by
// looking them up at each spread.
func (r *Runtime) jitDenseElems(src Value) ([]Value, bool) {
	if !src.IsObject() {
		return nil, false
	}
	o := src.Object()
	if r.objClass(o) != ClassArray || r.objProto(o) != r.proto.array || r.objValn(o) != 0 || r.objFlags(o)&objHasSparseElements != 0 || !r.jitArrayIterates() {
		return r.plainDenseElems(src)
	}
	els := r.objElems(o)
	if r.objFlags(o)&objSharedElems == 0 {
		for i := range els {
			if holeAt(&els[i]) {
				return nil, false
			}
		}
	}
	return els, true
}

// jitArrayIter is where an array of the realm's prototype with no
// property of its own finds its iteration's methods (jitArrayIterates):
// the validity cells of the chains from Array.prototype and from
// %ArrayIteratorPrototype%, and the places there of Symbol.iterator and
// of next.
type jitArrayIter struct {
	array, iter       *protoCell
	valuesAt, nexts   uintptr
	values, next      int32
	proto             uintptr
	valuesFn, nextFns uintptr
}

// Its layout is what native code reads (abi.IterCellArray).
var _ [0]struct{} = [unsafe.Offsetof(jitArrayIter{}.array) - abi.IterCellArray]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitArrayIter{}.iter) - abi.IterCellIter]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitArrayIter{}.valuesAt) - abi.IterValuesObj]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitArrayIter{}.nexts) - abi.IterNextObj]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitArrayIter{}.values) - abi.IterValuesAt]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitArrayIter{}.next) - abi.IterNextAt]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitArrayIter{}.proto) - abi.IterProto]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitArrayIter{}.valuesFn) - abi.IterValuesFn]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitArrayIter{}.nextFns) - abi.IterNextFn]struct{}{}

// jitArrayIterates reports whether an array of the realm's prototype with
// no property of its own iterates as Array.prototype's intrinsics do
// (usesIntrinsicArrayIterator): while neither chain's layout has changed
// since it was found so, its two methods are where they were, holding the
// intrinsics still.
func (r *Runtime) jitArrayIterates() bool {
	c := &r.jit.arrayIter
	if Object(c.proto) != r.proto.array || c.array == nil || !c.array.valid || !c.iter.valid {
		*c = jitArrayIter{}
		ap, ip := r.proto.array, r.proto.arrayIter
		key := r.atoms.internSymbol(r.wellKnown.iterator)
		values, next := r.objFindOwn(ap, key), r.objFindOwn(ip, atomNext)
		if values < 0 || next < 0 || r.objShape(ap).keys[values].flags&propAccessor != 0 || r.objShape(ip).keys[next].flags&propAccessor != 0 {
			return false
		}
		array, iter := r.chainCell(ap), r.chainCell(ip)
		if array == nil || iter == nil {
			return false
		}
		*c = jitArrayIter{array: array, iter: iter, values: values, next: next, valuesAt: uintptr(ap), nexts: uintptr(ip),
			proto: uintptr(ap), valuesFn: uintptr(r.arrayValuesFn), nextFns: uintptr(r.arrayIterNextFn)}
	}
	return r.objValAt(Object(c.valuesAt), int(c.values)) == Obj(r.arrayValuesFn) && r.objValAt(Object(c.nexts), int(c.next)) == Obj(r.arrayIterNextFn)
}

// jitCopyEntries is how many object spreads the runtime remembers how to
// make by their layouts (jitState's copies), which native code reads too
// (abi.CopyBits).
const jitCopyEntries = 1 << abi.CopyBits

// jitCopyEntry is an object spread Go made by the layouts, as V8's
// CloneObjectIC remembers a source's map and the result's: a source of
// layout src copied into a target of layout from, which the copy took to
// to, appending the source's values at slots, in order -- its enumerable
// own keys' (shapeKeys), none of which the target had. A source with a
// record of its index keys (ordelems.go) has its names' values at slots
// (recordNames) and its record at rec less one: the target is given a copy
// of the record after them, in a record taken from pool, with the most room
// a copy Go made for the entry had: as many values as its source had.
type jitCopyEntry struct {
	src, from, to *shape
	slots         []int32
	rec           int32
	block         int32 // number of values if slots are 0, 1, ... in order
	pool          *abi.ObjectPool
}

// The table's layout is what native code reads (abi.CopyEntrySize).
var _ [0]struct{} = [unsafe.Sizeof(jitCopyEntry{}) - abi.CopyEntrySize]struct{}{}
var _ [0]struct{} = [abi.CopyEntrySize - unsafe.Sizeof(jitCopyEntry{})]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitCopyEntry{}.src) - abi.CopySrc]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitCopyEntry{}.from) - abi.CopyFrom]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitCopyEntry{}.to) - abi.CopyTo]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitCopyEntry{}.slots) - abi.CopySlots]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitCopyEntry{}.rec) - abi.CopyRec]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitCopyEntry{}.block) - abi.CopyBlock]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(jitCopyEntry{}.pool) - abi.CopyPool]struct{}{}

// jitCopySlot is where an object spread of a source of layout src into a
// target of layout from is remembered (jitState's copies), as native code
// finds it (abi.CopyBits).
func jitCopySlot(src, from *shape) int {
	return int((src.number() ^ from.number()<<4) & (jitCopyEntries - 1))
}

// jitCopyFast makes object spread of o into t, an ordinary object, as an
// earlier spread of the same layouts made it (jitCopyLearn): the source's
// values appended, the target given the layout the copy took it to, with
// no key looked up -- as V8's CloneObjectIC copies a fast object's
// properties by its map. It reports whether it made it.
func (r *Runtime) jitCopyFast(t, o Object) bool {
	c := r.jit.copies
	s, from := r.objShape(o), r.objShape(t)
	if c == nil || s == nil || from == nil || r.objClass(o) != ClassObject {
		return false
	}
	e := &c[jitCopySlot(s, from)]
	if e.src != s || e.from != from || int(r.objValn(t)) != int(from.n) || int(r.objValn(o)) != int(s.n) {
		return false
	}
	var recRef heap.Ref
	if e.rec != 0 {
		// A record of one word: copied into one of the pool's, where its
		// values fit there.
		recRef = r.objValAt(o, int(e.rec-1)).HeapValue().Ref()
		if !r.isRecordWordRef(recRef) || r.objFlags(t)&(objElemRecord|objElemsWatched) != 0 {
			return false
		}
		if bits.OnesCount64(r.heap.RecordWordHeader(recRef).Mask) > int(e.pool.Room) {
			return false
		}
	}
	n := int(r.objValn(t)) + len(e.slots)
	if recRef != heap.RefNull {
		n++
	}
	if int(r.objValc(t)) < n || r.objFlags(t)&objInlineProps == 0 {
		if jitApartBreaks(e.to) {
			return false
		}
		if int(r.objValc(t)) < n {
			r.reserveTable(t, n)
		}
	}
	for _, i := range e.slots {
		r.objAppendVal(t, r.objValAt(o, int(i)))
	}
	if recRef != heap.RefNull {
		// Values from the pool, which native code takes from too; Go fills
		// it where it is empty.
		if e.pool.Count == 0 {
			r.jitFillRecords(e.pool)
			if e.pool.Count == 0 {
				return false
			}
		}
		e.pool.Count--
		dstRef := heap.Ref(e.pool.Refs[e.pool.Count])
		e.pool.Refs[e.pool.Count] = 0
		b := r.heap.RecordWordHeader(recRef).Mask
		k := bits.OnesCount64(b)
		r.heap.RecordWordHeader(dstRef).Mask = b
		srcVals := r.recordWordVals(recRef)[:k]
		for j, sv := range srcVals {
			r.heap.SetRecordWordSlot(dstRef, j, sv.HeapValue())
		}
		r.objAppendVal(t, Value(heap.RefValue(heap.TagElemsRecordSlot, dstRef)))
		r.objAddFlags(t, objElemRecord)
	}
	r.objSetShape(t, e.to)
	r.noteApart(t, apartReserved)
	if e.to.index == nil && int(r.objValn(t)) > linearScanLimit {
		r.objBuildIndex(t)
	}
	if verifyShapes {
		r.checkShape(t)
	}
	return true
}

// jitRestPooled is an object pattern's rest of o but the keys excluded, as
// one made before by o's layout (restByLayout), or 0 where there was none.
// It fills the pool native code takes the next ones from (abi.RestPool),
// where that is empty or not made yet: this one did not come from it. Only
// a rest whose values the object holds itself has a pool: native code
// writes them with no table's cards to mark.
func (r *Runtime) jitRestPooled(o Object, excluded []Value) Object {
	e := restKept[struct{}](r, o, excluded)
	if e == nil {
		return 0
	}
	if len(e.slots) > maxBlockRoom {
		if jitApartBreaks(e.to) {
			// Its values take a table apart, at a layout code relies on
			// having none: the caller's code is not to break under it.
			return 0
		}
		return restOf[struct{}](r, e, o)
	}
	if e.to.index == nil && len(e.slots) > linearScanLimit {
		// Its first object builds the layout's index, which native code
		// does not.
		return restOf[struct{}](r, e, o)
	}
	pool := (*abi.ObjectPool)(e.pool)
	if pool == nil {
		pool = &abi.ObjectPool{}
		e.pool = unsafe.Pointer(pool)
	}
	if pool.Count == 0 {
		pool.Size = poolGrown(pool)
		r.jitFillObjectPool(pool, e.proto, e.to, max(len(e.slots), 1))
		for _, p := range pool.Refs[:pool.Count] {
			// Its values before their count: a word that a call left on the
			// stack may have a collection come to an object still in the pool.
			for i := range len(e.slots) {
				r.heap.SetInlineProp(heap.Ref(p), uint8(i), Undefined.HeapValue())
			}
			r.heap.ObjSetValn(heap.Ref(p), uint32(len(e.slots)))
		}
		// The next collection, a minor one too, drains it (jitDrainRest) as
		// it looks at the layout's record.
		r.heap.TouchRecord(heap.RecordShape, r.objShape(o).recordID)
	}
	return restOf[struct{}](r, e, o)
}

// jitDrainRest empties e's pool at a collection, which keeps no object
// nothing has taken: the next rest fills it again. A pool being filled is
// the runtime's to trace (jitState's fillingPool).
func (r *Runtime) jitDrainRest(e *restLayout) {
	pool := (*abi.ObjectPool)(e.pool)
	if r.jit != nil && r.jit.fillingPool == pool {
		return
	}
	drainPool(pool)
}

// The layout of a rest kept by layout is what native code reads
// (abi.RestKeys).
var _ [0]struct{} = [unsafe.Offsetof(shapeSide{}.rest) - abi.SideRest]struct{}{}
var _ [0]struct{} = [restKeys - abi.RestMaxKeys]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(restLayout{}.keys) - abi.RestKeys]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(restLayout{}.next) - abi.RestNext]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(restLayout{}.proto) - abi.RestProto]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(restLayout{}.to) - abi.RestTo]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(restLayout{}.slots) - abi.RestSlots]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(restLayout{}.n) - abi.RestN]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(restLayout{}.block) - abi.RestBlock]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(restLayout{}.pool) - abi.RestPool]struct{}{}

// jitCopyLearn remembers how object spread of o into t made it, t having
// had layout from and n values before (jitCopyFast): where o is a plain
// object of a shared layout whose enumerable own keys are all data
// (shapeKeys), none of which t had -- each appended -- and t's layouts
// before and after are shared, the second the first's descendant by
// those keys, in their order, with the default attributes.
func (r *Runtime) jitCopyLearn(t, o Object, from *shape, n int) {
	c := r.shapeKeys(o)
	tShape := r.objShape(t)
	oShape := r.objShape(o)
	to := tShape
	var rec int32
	room, extra := 0, 0
	if r.objHasRecord(o) {
		// Its names, then a copy of its record after them, as the spread
		// of it makes them (copyDataProps), where the record is of one
		// word: one of the room this copy's has, taken from a pool.
		recRef, slotIdx := r.recordRefOf(o)
		made, _ := r.recordRefOf(t)
		if c = r.recordNames(o); c == nil || !r.isRecordWordRef(recRef) || !r.isRecordWordRef(made) ||
			r.objFlags(t)&objElemRecord == 0 || to == nil || to.key != atomElemsSlot || to.flags != propPrivate || to.unique || to.loose {
			return
		}
		rec, room, extra = slotIdx+1, max(int(r.heap.RecordWordHeader(made).Aux16), 1), 1
		to = to.parent
	}
	if c == nil || !c.copyable || from == nil || to == nil || from.unique || from.loose || to.unique || to.loose ||
		n != int(from.n) || int(r.objValn(t)) != n+len(c.slots)+extra || int(r.objValn(o)) != int(oShape.n) ||
		tShape.index == nil && int(tShape.n) > linearScanLimit {
		// Native code makes it as remembered (abi.CopyBits), and builds no
		// index: one the layout needs it has, made by this copy.
		return
	}
	k := to
	for i := len(c.atoms) - 1; i >= 0; i-- {
		if k == nil || k.key != c.atoms[i] || k.flags != propDefault {
			return
		}
		k = k.parent
	}
	if k != from {
		return
	}
	if r.jit.copies == nil {
		r.jit.copies = new([jitCopyEntries]jitCopyEntry)
	}
	if !tShape.unique {
		// The layout copies are given: a cache's, so that it does not change
		// in place. The entry goes with it once a major collection finds no
		// object of it (sweepJITWeak).
		remember(tShape)
	}
	e := jitCopyEntry{src: oShape, from: from, to: tShape, slots: c.slots, rec: rec}
	e.block = int32(len(c.slots))
	for i, slot := range c.slots {
		if int(slot) != i {
			e.block = 0
			break
		}
	}
	if rec != 0 {
		// Where a source had more indices than the last one's pool has room
		// for, both take from the larger.
		if old := &r.jit.copies[jitCopySlot(oShape, from)]; old.src == oShape && old.from == from && old.pool != nil {
			room = max(room, int(old.pool.Room))
		}
		e.pool = &abi.ObjectPool{Room: uint64(room)}
		r.jitFillRecords(e.pool)
	}
	r.jit.copies[jitCopySlot(oShape, from)] = e
}

// jitFillRecords fills pool, a copy's of objects with records of their index
// keys of one word (jitCopyEntry), with values of its room: twice as many
// each time it runs out, up to abi.PoolCapacity, as an object pool is
// filled.
func (r *Runtime) jitFillRecords(pool *abi.ObjectPool) {
	pool.Size = poolGrown(pool)
	pool.Count = 0
	if r.jit != nil {
		defer r.jit.filled(r.jit.fill(pool))
	}
	for i := range int(pool.Size) {
		ref, err := r.heap.AllocRecordWordCap(0, int(pool.Room))
		if err != nil {
			return
		}
		pool.Refs[i] = uint32(ref)
		pool.Count = uint64(i + 1)
	}
}

// jitLeafApply applies fd, a leaf's function of this realm (jitLeafOp),
// to this and args without a frame, as jitPlainCall does, where its check
// passes and it throws nothing; false otherwise, having done nothing.
func (r *Runtime) jitLeafApply(fd *funcData, this Value, args []Value) (Value, bool) {
	switch op := fd.elemOp; {
	case op >= elemNativeFirst:
		if !leafChecks[op](r, this, args) {
			return Undefined, false
		}
		v, err := r.callNative(fd, this, args)
		return v, err == nil
	case op > elemRandom:
		return leafOps[op](r, this, args, true)
	case op == elemPush:
		// Of other than one value (jitPlainCall).
		if r.meter != nil {
			return Undefined, false
		}
		return r.pushDense(this, args)
	}
	return r.collectionOp(fd.elemOp, this, args, true)
}

// jitCopyPlain reports whether copying o's own enumerable properties, as
// object spread and rest do, runs no script: an ordinary object or array,
// none of whose enumerable properties is an accessor -- no proxy, whose
// traps would run, no module namespace, whose bindings may throw.
func (r *Runtime) jitCopyPlain(o Object) bool {
	cls := r.objClass(o)
	if cls != ClassObject && cls != ClassArray {
		return false
	}
	for _, k := range r.objKeys(o) {
		if k.flags&(propAccessor|propEnumerable|propDeleted) == propAccessor|propEnumerable {
			return false
		}
	}
	return true
}
