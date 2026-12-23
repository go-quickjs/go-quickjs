//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math/bits"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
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
	args := jitGoArgsView(ctx, 0, n)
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
		if t.class != ClassObject {
			return Undefined, false
		}
		if !src.IsObject() {
			// A string's characters, in t's record of its indices, or
			// nothing.
			if jitGrowBreaks(t, 1) {
				return Undefined, false
			}
			return target, r.copyDataProps(t, src) == nil
		}
		o := src.Object()
		if r.jitCopyFast(t, o) {
			return target, true
		}
		if !jitCopyPlain(o) || jitGrowBreaks(t, int(o.valn)+1) {
			return Undefined, false
		}
		from, n := t.shape, int(t.valn)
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
			t.extOf().elems = append(t.elemsOf(), els...)
		}
		return target, true
	case bytecode.OpArrayPush:
		if arr := args[0]; arr.IsObject() {
			o := arr.Object()
			o.extOf().elems = append(o.elemsOf(), args[1])
		}
		return args[0], true
	case bytecode.OpSetProtoOf:
		obj, val := args[0], args[1]
		if obj.IsObject() {
			if o := obj.Object(); o.class == ClassObject && (o.valc == 0 || o.flags&objInlineProps == 0) {
				// Its table apart, now or as the prototype goes in it, at a
				// layout that is not asked here (jitAddApart).
				return Undefined, false
			}
			switch {
			case val.IsObject():
				obj.Object().setProto(val.Object())
			case val.IsNull():
				obj.Object().setProto(nil)
			}
		}
		return obj, true
	case bytecode.OpObjectRest:
		src, excluded := args[0], args[1:]
		if src.IsObject() && !jitCopyPlain(src.Object()) {
			return Undefined, false
		}
		for _, k := range excluded {
			if k.IsObject() {
				return Undefined, false
			}
		}
		if src.IsObject() {
			o := src.Object()
			if out := r.jitRestPooled(o, excluded); out != nil {
				return Obj(out), true
			}
			if int(o.valn) <= maxSlack && !o.hasRecord() {
				// No more names than an object's own allocation is made for.
				if out, ok := r.restShaped(o, excluded); ok {
					return Obj(out), true
				}
			}
			if jitApartBreaks(rootFor(ClassObject, r.proto.object)) {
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
		fd := callee.Object().fn()
		if fd == nil || !jitLeafOp(fd.elemOp) || fd.realm != nil && fd.realm != r.Realm {
			return Undefined, false
		}
		a := list.Object()
		if a.class != ClassArray || a.flags&objHasSparseElements != 0 {
			return Undefined, false
		}
		return r.jitLeafApply(fd, this, a.elemsOf())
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
		if o.class != ClassObject && o.class != ClassFunction || jitBreaksCode(o) {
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
		if o.class == ClassObject && o.flags&objExtensible != 0 && o != r.global {
			// An ordinary object's, as a literal's: CreateDataProperty of a
			// key it has not, or has as a property it may redefine, defines
			// it as defineOwnProp does (defineProperty's installProperty).
			if i := o.findOwn(k); (i < 0 || o.shape.keys[i].flags&propConfigurable != 0) && !jitGrowBreaks(o, 1) {
				return obj, r.defineOwnProp(o, k, val, flags) == nil
			}
		}
		if o.class == ClassObject && jitGrowBreaks(o, 1) {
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
		if o.class != ClassObject || o.flags&objExtensible == 0 {
			return Undefined, false
		}
		// The key's atom, which the call's word has in place of its name's
		// index (the VM's NativeCalls).
		key := Atom(in.A)
		if e := (shapeEdge{key, propDefault}); key.IsIndex() && jitGrowBreaks(o, 1) || !key.IsIndex() && jitAddApart(o, e) {
			return Undefined, false
		}
		if !key.IsIndex() {
			// An index is the record's (ordelems.go), which defineOwnProp
			// gives it.
			if next := o.transition(key, propDefault); next != nil {
				o.appendTransition(val, markProgram(next))
				return obj, true
			}
		}
		ok := r.defineOwnProp(o, key, val, propDefault) == nil
		markProgram(o.shape)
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
	if o.class != ClassArray || o.proto() != r.proto.array || o.valn != 0 || o.flags&objHasSparseElements != 0 || !r.jitArrayIterates() {
		return r.plainDenseElems(src)
	}
	els := o.elemsOf()
	if o.flags&objSharedElems == 0 {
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
	valuesAt, nexts   *Object
	values, next      int32
	proto             *Object
	valuesFn, nextFns *Object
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
	if c.proto != r.proto.array || c.array == nil || !c.array.valid || !c.iter.valid {
		*c = jitArrayIter{}
		ap, ip := r.proto.array, r.proto.arrayIter
		key := r.atoms.internSymbol(r.wellKnown.iterator)
		values, next := ap.findOwn(key), ip.findOwn(atomNext)
		if values < 0 || next < 0 || ap.shape.keys[values].flags&propAccessor != 0 || ip.shape.keys[next].flags&propAccessor != 0 {
			return false
		}
		array, iter := r.chainCell(ap), r.chainCell(ip)
		if array == nil || iter == nil {
			return false
		}
		*c = jitArrayIter{array: array, iter: iter, values: values, next: next, valuesAt: ap, nexts: ip,
			proto: ap, valuesFn: r.arrayValuesFn, nextFns: r.arrayIterNextFn}
	}
	return c.valuesAt.vals()[c.values].ref == unsafe.Pointer(r.arrayValuesFn) && c.nexts.vals()[c.next].ref == unsafe.Pointer(r.arrayIterNextFn)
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
// of the record after them, in a record taken from pool, made with the
// room of the source's record.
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
func (r *Runtime) jitCopyFast(t, o *Object) bool {
	c := r.jit.copies
	s, from := o.shape, t.shape
	if c == nil || s == nil || from == nil || o.class != ClassObject {
		return false
	}
	e := &c[jitCopySlot(s, from)]
	if e.src != s || e.from != from || int(t.valn) != int(from.n) || int(o.valn) != int(s.n) {
		return false
	}
	var rec *Value
	inBlock := false
	if e.rec != 0 {
		// A record of one word: copied into the room the target's own
		// allocation has for it, where that holds its values, else into
		// values from the pool, of no less room than the source's.
		if rec = &o.vals()[e.rec-1]; !recordWord(rec) || t.flags&(objElemRecord|objElemsWatched) != 0 {
			return false
		}
		if k := bits.OnesCount64(wordBits(rec)); t.recBlock != 0 && int(t.recBlock) >= k {
			inBlock = true
		} else if int(o.recRoom) > int(e.pool.Room) {
			return false
		}
	}
	n := int(t.valn) + len(e.slots)
	if rec != nil {
		n++
	}
	if int(t.valc) < n || t.flags&objInlineProps == 0 {
		if jitApartBreaks(e.to) {
			return false
		}
		if int(t.valc) < n {
			t.reserveTable(n)
		}
	}
	for _, i := range e.slots {
		t.appendVal(o.vals()[i])
	}
	if rec != nil && inBlock {
		// The source's values, as many as it has indices, to the target's
		// room, which keeps its size.
		b := wordBits(rec)
		k := bits.OnesCount64(b)
		d := (*Value)(t.recordBlockAt())
		copy(unsafe.Slice(d, k), wordValues(rec, o.recRoom)[:k])
		t.recRoom = t.recBlock
		t.appendVal(wordValue(b, d))
		t.flags |= objElemRecord
	} else if rec != nil {
		// Values from the pool, which native code takes from too; Go fills
		// it where it is empty.
		if e.pool.Count == 0 {
			jitFillRecords(e.pool)
		}
		e.pool.Count--
		d := (*Value)(e.pool.Objects[e.pool.Count])
		e.pool.Objects[e.pool.Count] = nil
		room := uint8(e.pool.Room)
		w := wordValue(wordBits(rec), d)
		copy(wordValues(&w, room), wordValues(rec, o.recRoom))
		t.recRoom = room
		t.appendVal(w)
		t.flags |= objElemRecord
	}
	t.shape = e.to
	t.noteApart(apartReserved)
	if e.to.index == nil && int(t.valn) > linearScanLimit {
		t.buildIndex()
	}
	if verifyShapes {
		checkShape(t)
	}
	return true
}

// jitRestPooled is an object pattern's rest of o but the keys excluded, as
// one made before by o's layout (restByLayout), or nil where there was
// none. It fills the pool native code takes the next ones from
// (abi.RestPool), where that is empty or not made yet: this one did not
// come from it.
func (r *Runtime) jitRestPooled(o *Object, excluded []Value) *Object {
	e := restKept[struct{}](r, o, excluded)
	if e == nil {
		return nil
	}
	if len(e.slots) > maxBlockRoom && jitApartBreaks(e.to) {
		// Its values take a table apart, at a layout code relies on having
		// none: the caller's code is not to break under it.
		return nil
	}
	if e.to.index == nil && len(e.slots) > linearScanLimit {
		// Its first object builds the layout's index, which native code
		// does not.
		return restOf[struct{}](e, o)
	}
	pool := (*abi.ObjectPool)(e.pool)
	if pool == nil {
		pool = &abi.ObjectPool{}
		e.pool = unsafe.Pointer(pool)
	}
	if pool.Count == 0 {
		if pool.Size == 0 {
			pool.Size = abi.PoolSize
		} else {
			pool.Size = min(2*pool.Size, abi.PoolCapacity)
		}
		jitFillObjectPool(pool, e.proto, e.to, max(len(e.slots), 1))
		for _, p := range pool.Objects[:pool.Count] {
			(*Object)(p).valn = uint32(len(e.slots))
		}
	}
	return restOf[struct{}](e, o)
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
func (r *Runtime) jitCopyLearn(t, o *Object, from *shape, n int) {
	c := r.shapeKeys(o)
	to := t.shape
	var rec int32
	room, extra := 0, 0
	if o.hasRecord() {
		// Its names, then a copy of its record after them, as the spread
		// of it makes them (copyDataProps), where the record is of one
		// word: values of its room taken from a pool.
		if c = r.recordNames(o); c == nil || !recordWord(o.recordSlot()) ||
			t.flags&objElemRecord == 0 || to == nil || to.key != atomElemsSlot || to.flags != propPrivate || to.unique || to.loose {
			return
		}
		rec, room, extra = o.findOwn(atomElemsSlot)+1, max(int(o.recRoom), 1), 1
		to = to.parent
	}
	if c == nil || !c.copyable || from == nil || to == nil || from.unique || from.loose || to.unique || to.loose ||
		n != int(from.n) || int(t.valn) != n+len(c.slots)+extra || int(o.valn) != int(o.shape.n) ||
		t.shape.index == nil && int(t.shape.n) > linearScanLimit {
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
	if to := t.shape; !to.unique {
		// The layout copies are given: kept, so that no sweep drops it.
		remember(to)
	}
	e := jitCopyEntry{src: o.shape, from: from, to: t.shape, slots: c.slots, rec: rec}
	e.block = int32(len(c.slots))
	for i, slot := range c.slots {
		if int(slot) != i {
			e.block = 0
			break
		}
	}
	if rec != 0 {
		e.pool = &abi.ObjectPool{Room: uint64(room)}
		jitFillRecords(e.pool)
	}
	r.jit.copies[jitCopySlot(o.shape, from)] = e
}

// jitFillRecords fills pool, a copy's of objects with records of their index
// keys of one word (jitCopyEntry), with values of its room: twice as many
// each time it runs out, up to abi.PoolCapacity, as an object pool is
// filled.
func jitFillRecords(pool *abi.ObjectPool) {
	if pool.Size == 0 {
		pool.Size = abi.PoolSize
	} else {
		pool.Size = min(2*pool.Size, abi.PoolCapacity)
	}
	for i := range int(pool.Size) {
		pool.Objects[i] = unsafe.Pointer(&make([]Value, pool.Room)[0])
	}
	pool.Count = pool.Size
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
		v, err := fd.native(r, this, args)
		return v, err == nil
	case op > elemRandom:
		return leafOps[op](r, this, args, true)
	case op == elemPush:
		// Of other than one value (jitPlainCall).
		if r.meter != nil {
			return Undefined, false
		}
		return r.pureElemOp(op, this, args, true)
	}
	return r.collectionOp(fd.elemOp, this, args, true)
}

// jitCopyPlain reports whether copying o's own enumerable properties, as
// object spread and rest do, runs no script: an ordinary object or array,
// none of whose enumerable properties is an accessor -- no proxy, whose
// traps would run, no module namespace, whose bindings may throw.
func jitCopyPlain(o *Object) bool {
	if o.class != ClassObject && o.class != ClassArray {
		return false
	}
	for _, k := range o.keys() {
		if k.flags&(propAccessor|propEnumerable|propDeleted) == propAccessor|propEnumerable {
			return false
		}
	}
	return true
}
