package vm

import (
	"math/bits"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Loop iteration.
//
// for-in and for-of are driven by the same three instructions -- a start, a
// step and an implicit end -- but their semantics differ enough that the state
// object carries both shapes. for-of speaks the iterator protocol, calling a
// user-visible next method that may run arbitrary code; for-in enumerates
// property keys, and takes a snapshot up front because the specification
// permits an implementation to ignore properties added during the loop.

// iterState is the loop cursor that OpForInStart and OpForOfStart push.
//
// What only for-in reads is kept apart, in a forInState of its own, so that
// a for-of's cursor -- every for-of's, spread's and array destructuring's
// -- with its object, fits 96 bytes. The object has no ext: its class,
// ClassCursor, says where the state is (cursorOf).
type iterState struct {
	// iter and next drive the for-of protocol.
	iter Value
	next Value

	// arr is set for a plain dense array iterated with the intrinsic array
	// iterator, where walking the elements directly is indistinguishable from
	// the protocol and costs no result object per step.
	arr Object
	// idx is how far arr's walk, or for-in's, has gone.
	idx int

	// forIn selects between the snapshot, which follows the state in its
	// forInObject (forInOf), and the protocol.
	forIn bool

	// asyncIter marks an iterator reached through Symbol.asyncIterator, whose
	// results are awaited whole. A synchronous iterator driven asynchronously
	// is the other case: its result is a plain object, and only the value
	// inside it is awaited.
	asyncIter bool

	// delegation marks the cursor of a `yield*`, which an exception or a
	// return unwinding past it never closes: whatever goes wrong inside a
	// delegation is the delegate's own doing -- its next, throw or return
	// failing, or a result that is not an object -- and the delegate is not
	// asked to return because of it. The one case that closes it, a throw
	// the delegate has no method for, closes it in iterResume.
	delegation bool

	done bool
	// released marks a cursor that its loop or pattern reads no more, for it
	// has closed it (iter_close) or the loop's step has found the end
	// (iter_next). Two of them are taken again: the last made over an array, a
	// Map or a Set or an iterator of one's (Runtime.ofLast), by the next loop or
	// pattern over any of these (arrCursor, mapCursorOf); and the last made over
	// a generator (genLast), by the next over a generator (lastGenCursor). It
	// follows done, where native code's close writes it (abi.IterReleased).
	released bool

	// mapStep is the state of iter, a Map's or Set's iterator of keys or
	// values whose next is the intrinsic one, as regStepNext finds it to be
	// at the first step, or mapCursorOf at the start: neither changes, and
	// native code steps it with no look at iter. It is nil for any other.
	mapStep *mapIterData
}

// forInState is what a for-in's cursor walks.
type forInState struct {
	// keys is the snapshot for-in walks, with the atoms it was built from:
	// a key is looked up again before it is visited, since the loop body may
	// have deleted it in the meantime.
	keys []Value
	// atoms is the first of the atoms the keys were made from, one a key
	// (keyAtoms): their count is the keys', which it need not repeat.
	atoms *Atom
	obj   Object
	// shapeID is the identity of obj's shape (shape.recordID) when the keys
	// are its own and came from its shape's cache, or are its names after a
	// record's indices (rec): while obj keeps it, nothing has been deleted
	// from it. forInNoShape, which no object's is, otherwise. The walk keeps
	// the shape (trace), so that no other is given its identity.
	shapeID uint32
	// indexKeys is, for an array whose keys were its elements 0 to
	// indexKeys-1 and nothing else, how many there were: they are walked
	// by index rather than snapshot (see startForIn).
	indexKeys int
	// rec is obj's record of its index keys where the first recKeys keys
	// are its indices (ordelems.go): one is still obj's while rec has it,
	// whatever shape obj has, and the keys after them are its layout's
	// names, still its own while obj keeps its shape. Where obj's record is
	// of one word (ordelems_word.go), rec is nil and recRef the record, and
	// an index is still obj's while that word has its bit.
	rec     *ordElems
	recKeys int
	recRef  heap.Ref
	// recWord is, of a record of one word, the word it was when the keys
	// were made: while recRef's is still it, recRef is still obj's
	// (retireRecordWord) and so is every index of the record.
	recWord uint64
	// layoutEnd is where the keys a step walks as a layout's names, with
	// nothing more asked of each, end: len(keys) where none is a record's
	// index (indexKeys for an array's), so that a step there is the end;
	// -1 where some are, whose step asks which kind each key is, and is
	// never there (startForIn).
	layoutEnd int
}

// forInNoShape is the shapeID of a walk whose keys are no layout's.
const forInNoShape = ^uint32(0)

// keyAtoms is the atoms of in's keys, one a key. Every place that sets the
// keys sets atoms with them: startForIn's branches, each of a cache's keys
// and atoms or of a snapshot it builds; the JIT's forInStart, from a
// layout's cache; and a copy of the whole state (forInAgain, forInCursor).
// Where there are no keys, atoms may be an address that is not the
// cursor's own -- an empty slice's -- and nothing reads through it.
func (in *forInState) keyAtoms() []Atom { return unsafe.Slice(in.atoms, len(in.keys)) }

// newIterObject wraps a cursor so that it can live on the operand stack. The
// object and the cursor are one allocation: every for-of, spread and array
// destructuring makes one.
func (r *Runtime) newIterObject(st iterState) Value {
	io := &iterObject{st: st}
	io.obj = r.newStateWith(ClassCursor, 0, io, unsafe.Sizeof(*io))
	return Obj(io.obj)
}

// noCursor is Runtime.cursorIs of no cursor: an object's bits with the
// reference that no object has, which no register holds.
const noCursor = uint64(heap.TagObject)

type iterObject struct {
	obj Object
	st  iterState
}

func (io *iterObject) TracePayload(v *heap.Visitor) {
	if io == nil {
		return
	}
	io.st.trace(v)
}

func (st *iterState) trace(v *heap.Visitor) {
	if st == nil {
		return
	}
	v.VisitValue(st.iter.HeapValue())
	v.VisitValue(st.next.HeapValue())
	if st.arr != 0 {
		v.VisitRef(heap.Ref(st.arr))
	}
	if st.forIn {
		in := st.forInOf()
		if in.obj != 0 {
			v.VisitRef(heap.Ref(in.obj))
		}
		for _, k := range in.keys {
			v.VisitValue(k.HeapValue())
		}
		if in.atoms != nil {
			for _, a := range in.keyAtoms() {
				v.VisitAtom(uint32(a))
			}
		}
		if in.rec != nil && in.rec.owner != heap.RefNull {
			v.VisitRef(in.rec.owner)
		}
		if in.recRef != heap.RefNull {
			v.VisitRef(in.recRef)
		}
		if in.shapeID != 0 && in.shapeID != forInNoShape {
			v.VisitRecord(heap.RecordShape, in.shapeID)
		}
	}
}

//go:noinline
func (r *Runtime) newForInObject(in *forInState, done bool) Value {
	fo := r.forInLast
	if fo == nil || done {
		return forInCursor[struct{}](r, in, done)
	}
	if !fo.st.done {
		if fo = fo.spare; fo == nil || !fo.st.done {
			return forInCursor[struct{}](r, in, done)
		}
		r.forInLast = fo
	}
	fo.st.done, fo.st.idx = false, 0
	forInAgain[struct{}](fo, in)
	r.heap.ObjectBarrier(heap.Ref(fo.obj))
	return Obj(fo.obj)
}

type forInObject struct {
	iterObject
	in forInState
	// spare is, of the runtime's last cursor (Runtime.forInLast), the one
	// it kept before, whose spare is this one: a loop around a loop has
	// each its own (forInCursor). Of any other cursor it says nothing.
	spare *forInObject
}

// forInOf is what st, the state of a for-in's cursor (forIn), walks: a field
// of the allocation st is in (forInCursor).
func (st *iterState) forInOf() *forInState {
	return &(*forInObject)(unsafe.Add(unsafe.Pointer(st), -int(unsafe.Offsetof(forInObject{}.st)))).in
}

// cursorAny is the state of the cursor v, read or not after its release, for
// who counts memory: nil if v is none. It asks for the payload's type, so that
// v may be made of any reference there is, an element record's too (cursorOf).
func (r *Runtime) cursorAny(v Value) *iterState {
	if h := r.head(v.Object()); headClass(h) == ClassCursor {
		switch d := r.refs.Payload(h).(type) {
		case *iterObject:
			return &d.st
		case *forInObject:
			return &d.st
		}
	}
	return nil
}

// cursorOf is the state of the cursor v, a register's, or nil if v is none. It
// is inlined in each instruction that reads a cursor, destructuring's one for
// every value among them, so it asks for the class alone and not for the type of
// the payload, which is one of three. A for...in's begins with what any other
// cursor's is. An object's element record (allocOrdElemsBox) does not, and is told
// by its value, whose tag is no object's (elemsRecordValue): v must be a value
// that a register or a slot has, never one made of a bare reference, for which
// there is cursorAny. A cursor that its loop or pattern has given back stops the
// run (cursorGone).
func (r *Runtime) cursorOf(v Value) *iterState {
	if v.IsObject() {
		if h := r.refs.Object(heap.Ref(v)); headClass(h) == ClassCursor {
			st := &(*iterObject)(r.refs.PayloadAddr(h)).st
			if st.idx == goneCursor {
				panic("vm: a cursor is read after its loop or pattern gave it back")
			}
			return st
		}
	}
	return nil
}

// What cursorOf takes a for...in's cursor for.
var _ [0]struct{} = [unsafe.Offsetof(forInObject{}.iterObject)]struct{}{}

// iterCursor is the cursor object o is of a loop over an iterable, a pattern or
// a delegation, or nil for anything else, a for...in's cursor among them: what
// an instruction that steps one asks in place, before cursorOf, whose check of
// one given back (goneCursor) it makes itself.
func (r *Runtime) iterCursor(o Object) *iterObject {
	h := r.head(o)
	if headClass(h) != ClassCursor {
		return nil
	}
	d, _ := r.refs.Payload(h).(*iterObject)
	return d
}

// startForIn snapshots the enumerable string keys of a value.
//
// The prototype chain is included, and a key shadowed by a nearer object is
// reported once, at the position where it is first found.
func (r *Runtime) startForIn(v Value) (Value, error) {
	st := &forInState{shapeID: forInNoShape}
	// null and undefined are not an error here: the loop simply runs zero
	// times, which is one of the few places JavaScript is forgiving.
	if v.IsNullish() {
		return r.newForInObject(st, true), nil
	}
	var o Object
	if v.IsObject() {
		o = v.Object()
	} else {
		var err error
		if o, err = r.toObject(v); err != nil {
			return Undefined, err
		}
	}
	st.obj = o
	h := r.head(o)
	s := r.headShape(h)
	flags, cls := headFlags(h), headClass(h)

	// The walk ends at the last object up the chain that could add a key.
	// Beyond it are objects with nothing enumerable -- Array.prototype and
	// Object.prototype are -- whose keys could only shadow keys that nothing
	// further up adds. When that is the object itself, its own keys are
	// distinct and none needs remembering.
	last := o
	if !protosNoEnum[struct{}](r, r.headProto(h, s)) {
		for cur := r.objProto(o); cur != 0; cur = r.objProto(cur) {
			if !r.noEnumerableKeys(cur) {
				last = cur
			}
		}
	}
	if last == o {
		shared := s != nil && !s.unique
		if cls == ClassObject && shared && flags&objElemRecord == 0 && (flags&objHasExt == 0 || len(r.objElems(o)) == 0) {
			// A plain object of a shared layout with no elements: the keys
			// its layout has, made once for every loop over one of it.
			c := s.keptForIn()
			if c == nil {
				c = r.shapeKeys(o)
			}
			st.keys, st.atoms, st.shapeID = c.keys, unsafe.SliceData(c.atoms), s.recordID
			st.layoutEnd = len(c.keys)
			return r.newForInObject(st, false), nil
		}
		if flags&objElemRecord != 0 {
			// The runtime's last record keys, of its layout, and of the
			// indices its record of one word still has: nothing more asked,
			// as the JIT's forInStart takes them.
			d := &r.dictKeys
			if d.word && d.n > 0 && d.at >= 0 && d.shape == s && shared {
				ref := r.objValAt(o, d.at/heap.ValueSize).HeapValue().Ref()
				if r.isRecordWordRef(ref) && r.heap.RecordWordHeader(ref).Mask == d.bits {
					st.keys, st.atoms, st.shapeID = d.keys.keys, unsafe.SliceData(d.keys.atoms), s.recordID
					st.recWord, st.recKeys, st.recRef, st.layoutEnd = d.bits, d.n, ref, -1
					return r.newForInObject(st, false), nil
				}
			}
			ref, slotIdx := r.recordRefOf(o)
			if c, s := r.recordForInAt(o, slotIdx, ref); c != nil {
				st.keys, st.atoms = c.keys, unsafe.SliceData(c.atoms)
				if s != nil {
					st.shapeID = s.recordID
				}
				if !r.isRecordWordRef(ref) {
					st.rec = r.ordElemsOfRef(ref)
					st.recKeys = int(st.rec.n)
				} else {
					st.recRef, st.recWord = ref, r.heap.RecordWordHeader(ref).Mask
					st.recKeys = bits.OnesCount64(st.recWord)
				}
				st.layoutEnd = -1
				if st.recKeys == 0 {
					st.layoutEnd = len(c.keys)
				}
				return r.newForInObject(st, false), nil
			}
		}
		if cls == ClassArray {
			// An array whose keys are its elements and nothing else has the
			// keys 0 to its length less one, which need no snapshot: they
			// are made as they are reached.
			if n, ok := r.elemKeysOnly(o); ok {
				st.indexKeys = n
				st.layoutEnd = n
				return r.newForInObject(st, false), nil
			}
		}
		if cls == ClassObject && (flags&objHasExt == 0 || len(r.objElems(o)) == 0) {
			if c := dictForIn[struct{}](r, o, s); c != nil {
				st.keys, st.atoms, st.shapeID = c.keys, unsafe.SliceData(c.atoms), s.recordID
				st.layoutEnd = len(c.keys)
				return r.newForInObject(st, false), nil
			}
			if ks, ok := r.tableKeys(o); ok {
				st.keys, st.atoms = ks.keys, unsafe.SliceData(ks.atoms)
				st.layoutEnd = len(ks.keys)
				return r.newForInObject(st, false), nil
			}
			st.keys, st.atoms = nil, nil
		}
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	var atoms []Atom // gcroot: each is pinned (pinKeys)
	var seen map[Atom]bool
	if last != o {
		seen = make(map[Atom]bool)
	}
	for cur := o; ; cur = r.objProto(cur) {
		keys, err := r.ownKeysOf(cur, false)
		if err != nil {
			return Undefined, err
		}
		r.pinKeys(keys)
		st.keys, atoms = slices.Grow(st.keys, len(keys)), slices.Grow(atoms, len(keys))
		for _, k := range keys {
			if seen != nil {
				if seen[k] {
					continue
				}
				seen[k] = true
			}
			// A non-enumerable property still shadows an enumerable one of the
			// same name further up the chain, which is why it is recorded in
			// seen before being skipped.
			enumerable, err := r.isEnumerable(cur, k)
			if err != nil {
				return Undefined, err
			}
			if !enumerable {
				continue
			}
			key := Str(r.keyString(k))
			r.heap.PinValue(key.HeapValue())
			st.keys = append(st.keys, key)
			atoms = append(atoms, k)
		}
		if cur == last {
			break
		}
	}
	st.atoms = unsafe.SliceData(atoms)
	st.layoutEnd = len(st.keys)
	return r.newForInObject(st, false), nil
}

// tableKeys is the enumerable keys of o, a plain object with no elements,
// from its table: or false where one of its keys is an index, which comes
// first, in order of its value, and the list must be sorted.
func (r *Runtime) tableKeys(o Object) (forInKeys, bool) {
	if r.objFlags(o)&objElemRecord != 0 {
		return forInKeys{}, false
	}
	ks := r.objKeys(o)
	out := forInKeys{keys: make([]Value, 0, len(ks)), atoms: make([]Atom, 0, len(ks))}
	for _, p := range ks {
		if p.flags&propDeleted != 0 {
			continue
		}
		if _, ok := r.atoms.arrayIndex(p.key); ok {
			return forInKeys{}, false
		}
		if p.flags&(propEnumerable|propPrivate) == propEnumerable && !r.atoms.IsSymbol(p.key) {
			out.keys = append(out.keys, Str(r.keyString(p.key)))
			out.atoms = append(out.atoms, p.key)
		}
	}
	return out, true
}

// keptForIn is the keys shapeKeys has made for objects of the layout s, or nil.
func (s *shape) keptForIn() *forInKeys {
	if s.side == nil {
		return nil
	}
	return s.side.forIn
}

func (r *Runtime) shapeKeys(o Object) *forInKeys {
	s := r.objShape(o)
	if r.objClass(o) != ClassObject || r.objHasIndexed(o) || s == nil || s.unique {
		return nil
	}
	if sd := s.side; sd == nil || sd.forIn == nil {
		c := &forInKeys{copyable: true}
		for _, k := range r.objOwnKeys(o, false, r.atoms) {
			if i := r.objFindOwn(o, k); i >= 0 && r.objShape(o).keys[i].flags&(propEnumerable|propPrivate|propDeleted) == propEnumerable {
				c.keys = append(c.keys, Str(r.keyString(k)))
				c.atoms = append(c.atoms, k)
				c.slots = append(c.slots, i)
				if r.objShape(o).keys[i].flags&propAccessor != 0 {
					c.copyable, c.getters = false, true
				}
			}
		}
		for _, p := range r.objKeys(o) {
			if p.flags&(propEnumerable|propPrivate|propDeleted) == propEnumerable && r.atoms.IsSymbol(p.key) {
				c.copyable, c.getters = false, false
				break
			}
		}
		keepForIn[struct{}](r, s, c)
	}
	return s.side.forIn
}

func (r *Runtime) elemKeysOnly(o Object) (int, bool) {
	if r.objClass(o) != ClassArray || r.objFlags(o)&objHasSparseElements != 0 {
		return 0, false
	}
	for _, p := range r.objKeys(o) {
		if p.flags&(propEnumerable|propDeleted) == propEnumerable {
			return 0, false
		}
	}
	els := r.objElems(o)
	for i := range els {
		if holeAt(&els[i]) {
			return 0, false
		}
	}
	return len(els), true
}

func (r *Runtime) noEnumerableKeys(o Object) bool {
	cls := r.objClass(o)
	if cls != ClassObject && cls != ClassArray || r.objHasIndexed(o) || r.proxyOf(o) != nil {
		return false
	}
	for _, p := range r.objKeys(o) {
		if p.flags&(propEnumerable|propDeleted) == propEnumerable {
			return false
		}
	}
	return true
}

// startForOf opens an iterator over a value.
func (r *Runtime) startForOf(v Value) (Value, error) {
	// A plain dense array walked with the intrinsic iterator is stepped
	// directly: the protocol would allocate an iterator and a result object per
	// element, and nothing could tell the difference. The length is read again
	// at each step, so an array that grows or shrinks while it is iterated is
	// seen to, as the real iterator would see it.
	if v.IsObject() {
		o := v.Object()
		if r.objClass(o) == ClassArray && r.objFlags(o)&objHasSparseElements == 0 &&
			r.usesIntrinsicArrayIterator(o) {
			return arrCursor[struct{}](r, o), nil
		}
		// A generator whose iterator method and next are the intrinsics,
		// inherited through ordinary objects, is its own iterator, and
		// that next is what the loop calls: nothing could see them looked
		// up, or the iterator method called.
		if r.objClass(o) == ClassGenerator {
			if next := r.generatorIteration(o); next != 0 {
				return genCursor(r, o, next), nil
			}
		}
		// So is a Map's or a Set's iterator, and a Map or a Set makes one,
		// with nothing looked up and nothing called.
		if c := mapCursorOf[struct{}](r, o); !c.IsUndefined() {
			return c, nil
		}
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	if v.IsHeapRef() {
		r.heap.PinValue(v.HeapValue())
	}
	method, err := r.getValueProp(v, r.atoms.internSymbol(r.wellKnown.iterator))
	if err != nil {
		return Undefined, err
	}
	if !r.isCallable(method) {
		return Undefined, r.throwTypeError("%s is not iterable", r.describe(v))
	}
	if method.IsHeapRef() {
		r.heap.PinValue(method.HeapValue())
	}
	iter, err := r.call(method, v, nil)
	if err != nil {
		return Undefined, err
	}
	return r.openIterator(iter)
}

// openIterator is the cursor of iter, what an iterable's Symbol.iterator
// returned. It pins nothing: native code comes here with no handle scope open
// (jitRegIterCallMade), and iter lies on the stack, which a collection reads.
func (r *Runtime) openIterator(iter Value) (Value, error) {
	// The method is read now and called later, and only the call requires it
	// to be callable: an iterator closed before it is ever stepped -- which a
	// destructuring pattern abandoned part-way through is -- never has to have
	// had a next at all.
	next, err := r.getValueProp(iter, atomNext)
	if err != nil {
		return Undefined, err
	}
	return r.newIterObject(iterState{iter: iter, next: next}), nil
}

// iterNext advances a cursor, reporting whether a value was produced.
func (r *Runtime) iterNext(cursor Value) (Value, bool, error) {
	st := r.cursorOf(cursor)
	if st == nil || st.done {
		return Undefined, false, nil
	}

	if st.arr != 0 {
		// The walk goes to the array's length, as the iterator's does, not
		// to the end of its dense storage: freezing an array, or writing far
		// past its end, moves elements out of it.
		if st.idx >= int(r.objArrayLen(st.arr)) {
			st.done = true
			return Undefined, false, nil
		}
		i := st.idx
		st.idx++
		if i < len(r.objElems(st.arr)) {
			if v := r.objElems(st.arr)[i]; !isHole(v) {
				return v, true, nil
			}
		}
		// Anything else is read as the iterator's Get reads it: a hole through
		// the prototype chain, an element with attributes from the table.
		got, err := r.getProp(st.arr, r.atoms.indexAtom(uint32(i)), Obj(st.arr))
		if err != nil {
			st.done = true
		}
		return got, err == nil, err
	}

	if st.forIn {
		in := st.forInOf()
		// An array's elements, walked by index: one still in its dense
		// storage is still there, and one that is not is looked for.
		for st.idx < in.indexKeys {
			i := st.idx
			st.idx++
			if els := r.objElems(in.obj); i < len(els) && !holeAt(&els[i]) {
				return Str(r.keyString(r.atoms.indexAtom(uint32(i)))), true, nil
			}
			key := r.atoms.indexAtom(uint32(i))
			has, err := r.hasPropErr(in.obj, key)
			if err != nil {
				st.done = true
				return Undefined, false, err
			}
			if has {
				return Str(r.keyString(key)), true, nil
			}
		}
		for st.idx < len(in.keys) {
			k, key := in.keys[st.idx], in.keyAtoms()[st.idx]
			rec := st.idx < in.recKeys
			st.idx++
			if rec && (in.rec != nil && in.rec.has(key.Index()) ||
				in.rec == nil && r.objHasRecord(in.obj) && r.recHas(in.obj, key.Index())) {
				return k, true, nil
			}
			if in.obj != 0 && (rec || r.heap.ObjectHeader(heap.Ref(in.obj)).Aux32 != in.shapeID) {
				has, err := r.hasPropErr(in.obj, key)
				if err != nil {
					st.done = true
					return Undefined, false, err
				}
				if !has {
					continue
				}
			}
			return k, true, nil
		}
		st.done = true
		return Undefined, false, nil
	}

	// A result the iterator has handed over is the iterator's last word: if
	// reading done or value from it throws, the iteration is over and the
	// iterator is not asked to return. It was not the loop that gave up.
	val, ok, err := r.stepIter(st.iter, st.next)
	if !ok {
		st.done = true
	}
	return val, ok, err
}

// The built-in next methods a loop steps itself; see funcData.iterNext.
const (
	iterNextMap = 1 + iota
	iterNextGenerator
	iterNextArray
	iterNextHelper
)

// stepIter calls an iterator's next method and reads its result: the value,
// or false once the iterator is done or has failed.
//
// A built-in next of this realm -- a Map or Set iterator's, an array
// iterator's, a generator's -- is applied directly, without the result object
// it would make: a loop reads only the object's own done and value, which
// nothing could have changed, so the object is never seen. An array
// iterator's and a generator's next still have their frames, which a getter
// it runs, or a stack trace taken in the generator's body, sees -- but for
// an array iterator's present dense element (canReadDense), whose read runs
// no getter and so is made without one. A result a generator hands over
// from a yield* is the delegate's own object, and is read as any other.
func (r *Runtime) stepIter(iter, next Value) (Value, bool, error) {
	var res Value
	have := false
	if gn := r.genNextFn; gn != 0 && next.isObjPtr(gn) && iter.IsObject() {
		// A generator's next of this realm, which is the one next whose
		// identity says so, found first: a loop over a generator steps
		// it at every value.
		if it := iter.Object(); r.objClass(it) == ClassGenerator {
			if g := r.genOf(it); g != nil {
				if err := r.tick(); err != nil {
					return Undefined, false, err
				}
				// next's frame, as nativeFrame makes it, written out, its
				// pushFrame too: called, each cost the call and the registers
				// saved around it.
				if r.frameDepth >= r.maxFrames {
					return Undefined, false, r.throwRangeError("maximum call stack size exceeded")
				}
				off := r.frameDepth - r.frameBase
				if uint(off) >= uint(len(r.cur)) {
					r.seekFrameBlock()
					off = r.frameDepth - r.frameBase
				}
				r.frameDepth++
				if r.frameDepth > r.frameHigh {
					r.frameHigh = r.frameDepth
				}
				f := &r.cur[off]
				f.cl = nil
				f.native = r.objFn(gn).name.text()
				f.this = iter
				f.newTarget = Undefined
				f.callee = gn
				f.args = nil
				f.thisRef = nil
				f.withScopes = nil
				f.evalVars = 0
				if len(f.handlers) != 0 {
					f.handlers = f.handlers[:0]
				}
				if len(f.openUpvalues) != 0 {
					f.openUpvalues = f.openUpvalues[:0]
				}
				got, err := r.resumeFull(g, Undefined, resumeNext)
				r.frameDepth--
				if err != nil {
					return Undefined, false, err
				}
				if !got.raw() || !got.value.IsObject() {
					return got.value, !got.done(), nil
				}
				res, have = got.value, true
			}
		}
	} else if next.IsObject() && iter.IsObject() {
		n, it := next.Object(), iter.Object()
		if fd := r.objFn(n); fd != nil && fd.iterNext != 0 && (fd.realm == nil || fd.realm == r.Realm) {
			switch fd.iterNext {
			case iterNextMap:
				if d, ok := r.objData(it).(*mapIterData); ok {
					if err := r.tick(); err != nil {
						return Undefined, false, err
					}
					v, ok := r.mapIterStep(d)
					return v, ok, nil
				}
			case iterNextArray:
				// An array iterator over what is not an array -- arguments,
				// a typed array, a string's wrapper, entries() -- reads the
				// length and the element as next does, which may run a
				// getter, so next's frame is there for it to see.
				if d, ok := r.objData(it).(*arrayIterData); ok {
					if d.canReadDense(r) {
						if v, ok := d.a.dense(d.i); ok {
							d.advanceDense(r)
							return v, true, nil
						}
					}
					if err := r.pushNativeFrame(n, iter, nil, Undefined); err != nil {
						return Undefined, false, err
					}
					v, ok, err := r.arrayIterStep(d)
					r.frameDepth--
					return v, ok, err
				}
			case iterNextHelper:
				// An iterator helper's next, whose value is its pipeline's
				// next, made here as next makes it: in next's frame, which
				// the callbacks it runs see in a stack trace, and refused for
				// a helper already running, as next refuses it.
				if r.objClass(it) == ClassIteratorHelper {
					if err := r.pushNativeFrame(n, iter, nil, Undefined); err != nil {
						return Undefined, false, err
					}
					h, err := r.helperOf(iter, "Iterator Helper.prototype.next")
					if err != nil {
						r.frameDepth--
						return Undefined, false, err
					}
					v, ok, err := r.advanceHelper(h)
					r.frameDepth--
					return v, ok, err
				}
			}
		}
	}
	if !have {
		var err error
		if res, err = r.call(next, iter, nil); err != nil {
			return Undefined, false, err
		}
	}
	if !res.IsObject() {
		return Undefined, false, r.throwTypeError("an iterator result must be an object")
	}
	done, err := r.getValueProp(res, atomDone)
	if err != nil {
		return Undefined, false, err
	}
	if r.Truthy(done) {
		return Undefined, false, nil
	}
	val, err := r.getValueProp(res, atomValue)
	if err != nil {
		return Undefined, false, err
	}
	return val, true, nil
}

// closeIter runs an iterator's return method when a loop exits early, which is
// how a generator learns that nothing more will be requested of it.
func (r *Runtime) closeIter(cursor Value) {
	st := r.cursorOf(cursor)
	if st == nil || st.forIn || st.done || st.arr != 0 && !r.unwalkToClose(cursor, st) {
		return
	}
	st.done = true
	r.closeIterator(st.iter, nil)
}

// spreadInto appends the elements of an iterable to an array.
func (r *Runtime) spreadInto(arr Object, src Value) error {
	before := cap(r.objElemsRoom(arr))
	// A plain dense array is copied directly, without the protocol's iterator
	// and a result for each element: by far the common case.
	if els, holes, ok := r.spreadElems(src); ok && !holes {
		if !r.objAppendElems(arr, els) { // elems: arr is a literal in the making, which no script has, and so not src
			return r.stopped
		}
	} else if ok {
		if !r.objAppendHoley(arr, els) { // elems: arr is a literal in the making, which no script has, and so not src
			return r.stopped
		}
	} else if err := r.iterate(src, func(v Value) error {
		return r.appendResult(arr, v)
	}); err != nil {
		return err
	}
	if r.meter != nil {
		return r.chargeGrowth(arr, int64(cap(r.objElemsRoom(arr))-before)*valueSize)
	}
	return nil
}

// plainDenseElems returns an array's elements when reading them directly is
// indistinguishable from walking it with the iteration protocol.
//
// Three things rule that out: an own Symbol.iterator, which would mean skipping
// user code; elements that have moved into the property table, which freezing
// and defineProperty both do; and a hole, which the protocol would look up the
// prototype chain for rather than report as undefined.
func (r *Runtime) plainDenseElems(src Value) ([]Value, bool) {
	if !src.IsObject() {
		return nil, false
	}
	o := src.Object()
	h := r.head(o)
	if headClass(h) != ClassArray || headFlags(h)&objHasSparseElements != 0 || !r.usesIntrinsicArrayIterator(o) {
		return nil, false
	}
	// Shared literal storage contains constants at every index. A write
	// that could introduce a hole detaches the array first.
	elems := r.objElems(o)
	if headFlags(h)&objSharedElems == 0 {
		for _, el := range elems {
			if isHole(el) {
				return nil, false
			}
		}
	}
	return elems, true
}

// spreadElems is plainDenseElems that takes an array with holes too, which
// it says it has: its iteration gives undefined for each (objAppendHoley),
// where no prototype of it has an element or an index (noInheritedIndices).
func (r *Runtime) spreadElems(src Value) (elems []Value, holes, ok bool) {
	if !src.IsObject() {
		return nil, false, false
	}
	o := src.Object()
	h := r.head(o)
	if headClass(h) != ClassArray || headFlags(h)&objHasSparseElements != 0 || !r.usesIntrinsicArrayIterator(o) {
		return nil, false, false
	}
	elems = r.objElems(o)
	if headFlags(h)&objSharedElems == 0 {
		for _, el := range elems {
			if isHole(el) {
				return elems, true, r.headProto(h, r.headShape(h)) == r.proto.array && r.noInheritedIndices(o)
			}
		}
	}
	return elems, false, true
}

// objAppendHoley is objAppendElems with undefined for each hole of elems.
func (r *Runtime) objAppendHoley(o Object, elems []Value) bool {
	n := r.heap.ObjElemsLen(heap.Ref(o))
	if !r.objAppendElems(o, elems) {
		return false
	}
	for i, end := n, r.heap.ObjElemsLen(heap.Ref(o)); i < end; i++ {
		if isHole(r.objElems(o)[i]) {
			r.storeElem(o, i, Undefined)
		}
	}
	return true
}

// usesIntrinsicArrayIterator reports whether an array still iterates the way
// Array.prototype does.
//
// Anything else -- a replaced %ArrayIteratorPrototype%.next, an own
// Symbol.iterator, a replaced one on the prototype, or none at all, which `delete Array.prototype[Symbol.iterator]` leaves -- means
// the fast path would answer differently from the protocol. The last case is
// the one that matters most: without an iterator, destructuring an array is a
// TypeError, and a fast path that skipped the lookup would quietly succeed.
//
// It is of the realm of the running function: an array of another inherits from
// another Array.prototype, and is walked up from.
func (r *Runtime) usesIntrinsicArrayIterator(o Object) bool {
	if h := r.head(o); headClass(h) == ClassArray && r.refs.PropsLen(h) == 0 && r.headProto(h, r.headShape(h)) == r.proto.array {
		if w := &r.arrayWalk; w.method != nil && w.method.valid && w.next.valid || r.arrayWalkFound() {
			return r.headVal(r.head(r.proto.array), r.arrayIteratorSlot).isObjPtr(r.arrayValuesFn) &&
				r.headVal(r.head(r.proto.arrayIter), r.arrayNextSlot).isObjPtr(r.arrayIterNextFn)
		}
	}
	// The iterator's next is called for each element, so a replaced one is
	// as much a different way of iterating as a replaced Symbol.iterator.
	key := r.atoms.internSymbol(r.wellKnown.iterator)
	if p := r.objGetOwn(r.proto.arrayIter, atomNext); !p.ok() || p.isAccessor() ||
		!p.value().IsObject() || p.value().Object() != r.arrayIterNextFn {
		return false
	}
	for cur := o; cur != 0; cur = r.objProto(cur) {
		if r.objClass(cur) == ClassProxy {
			return false
		}
		if p := r.objGetOwn(cur, key); p.ok() {
			return !p.isAccessor() && p.value().IsObject() &&
				p.value().Object() == r.arrayValuesFn
		}
	}
	return false
}

// arrayWalk says that Array.prototype[Symbol.iterator] and
// %ArrayIteratorPrototype%.next are data properties at the places the realm
// made them at (arrayIteratorSlot, arrayNextSlot): while both cells, of the
// chains from the two prototypes, are valid. A deletion, an accessor in the
// place of either and a table made anew change the layout, which ends a cell.
// Another value does not, and is to be compared.
type arrayWalk struct {
	_            [0]func() // nothing compares two
	method, next *protoCell
}

// arrayWalkFound reports whether both methods are data properties at their
// places, and keeps that in arrayWalk where the chains have cells.
func (r *Runtime) arrayWalkFound() bool {
	r.arrayWalk = arrayWalk{}
	// Its atom, which the symbol keeps; 0, no key's, while it has none.
	key := Atom((*heap.SymbolObj)(r.refs.Ptr(heap.Ref(r.wellKnown.iterator))).Atom)
	if _, ok := r.slotData(r.proto.array, r.arrayIteratorSlot, key); !ok {
		return false
	}
	if _, ok := r.slotData(r.proto.arrayIter, r.arrayNextSlot, atomNext); !ok {
		return false
	}
	if method, next := r.chainCell(r.proto.array), r.chainCell(r.proto.arrayIter); method != nil && next != nil {
		r.arrayWalk.method, r.arrayWalk.next = method, next
	}
	return true
}

// intrinsicSlot checks the original slot directly. Deleting, replacing
// or redefining a method is observable even if its slot number survives.
func (r *Runtime) intrinsicSlot(o Object, i int32, key Atom, fn Object) bool {
	h := r.head(o)
	if uint32(i) >= r.refs.PropsLen(h) {
		return false
	}
	k := &r.headShape(h).keys[i]
	return k.key == key && k.flags&(propDeleted|propAccessor|propPrivate) == 0 && r.headVal(h, i).sameBits(Obj(fn))
}

// slotData is the value of o's data property key where it is at i, the place
// it was made at, and whether it is there still: deleted, or an accessor now,
// or made again elsewhere, it is to be looked up.
func (r *Runtime) slotData(o Object, i int32, key Atom) (Value, bool) {
	h := r.head(o)
	if uint32(i) >= r.refs.PropsLen(h) {
		return Undefined, false
	}
	k := &r.headShape(h).keys[i]
	return r.headVal(h, i), k.key == key && k.flags&(propDeleted|propAccessor|propPrivate) == 0
}

// iteratorMethod is v[Symbol.iterator], read where the realm made it for an
// array, a Map or a Set that has no property of its own and inherits from its
// realm's prototype.
func (r *Runtime) iteratorMethod(v Value) (Value, error) {
	key := r.atoms.internSymbol(r.wellKnown.iterator)
	if v.IsObject() {
		if h := r.head(v.Object()); r.refs.PropsLen(h) == 0 {
			p, slot := Object(0), int32(0)
			switch headClass(h) {
			case ClassArray:
				p, slot = r.proto.array, r.arrayIteratorSlot
			case ClassMap:
				p, slot = r.proto.mapProto, r.mapWalks[0].slot
			case ClassSet:
				p, slot = r.proto.setProto, r.mapWalks[1].slot
			}
			if p != 0 && r.headProto(h, r.headShape(h)) == p {
				if m, ok := r.slotData(p, slot, key); ok {
					return m, nil
				}
			}
		}
	}
	return r.getValueProp(v, key)
}

// iteratorNext is iter.next, read where the realm made it for an array's, a
// Map's or a Set's iterator, as iteratorMethod reads the method.
func (r *Runtime) iteratorNext(iter Value) (Value, error) {
	if iter.IsObject() {
		if h := r.head(iter.Object()); headClass(h) == ClassIterator && r.refs.PropsLen(h) == 0 {
			slot := int32(-1)
			p := r.headProto(h, r.headShape(h))
			switch p {
			case r.proto.arrayIter:
				slot = r.arrayNextSlot
			case r.proto.mapIter:
				slot = r.mapWalks[0].nextSlot
			case r.proto.setIter:
				slot = r.mapWalks[1].nextSlot
			}
			if slot >= 0 && p != 0 {
				if next, ok := r.slotData(p, slot, atomNext); ok {
					return next, nil
				}
			}
		}
	}
	return r.getValueProp(iter, atomNext)
}

func (r *Runtime) generatorIteration(o Object) Object {
	if r.genNextFn == 0 {
		return 0
	}
	if c := &r.genIteration; c.from != 0 {
		h := r.head(o)
		if p := r.headProto(h, r.headShape(h)); p != 0 && r.refs.PropsLen(h) == 0 {
			ph := r.head(p)
			if headClass(ph) == ClassObject && r.refs.PropsLen(ph) == 0 && r.headProto(ph, r.headShape(ph)) == c.from && c.holds(r, r.genNextFn) {
				return r.genNextFn
			}
		}
	}
	iterKey := r.atoms.internSymbol(r.wellKnown.iterator)
	iter, next := ownProp{i: -1}, ownProp{i: -1}
	for cur := o; cur != 0 && (!iter.ok() || !next.ok()); cur = r.objProto(cur) {
		if r.objClass(cur) != ClassObject && r.objClass(cur) != ClassGenerator {
			return 0
		}
		if !iter.ok() {
			iter = r.objGetOwn(cur, iterKey)
		}
		if !next.ok() {
			next = r.objGetOwn(cur, atomNext)
		}
	}
	if !iter.ok() || !next.ok() || iter.flags()&(propAccessor|propPrivate|propDeleted) != 0 ||
		next.flags()&(propAccessor|propPrivate|propDeleted) != 0 ||
		!iter.value().IsObject() || iter.value().Object() != r.genIterFn ||
		!next.value().IsObject() || next.value().Object() != r.genNextFn {
		return 0
	}
	if r.objValn(o) == 0 && r.emptyPrototype(r.objProto(o)) && r.objProto(r.objProto(o)) != 0 {
		if cell := r.chainCell(r.objProto(r.objProto(o))); cell != nil {
			r.genIteration = genIterationCache{from: r.objProto(r.objProto(o)), cell: cell, next: next, iter: iter}
		}
	}
	return r.genNextFn
}

func (r *Runtime) emptyPrototype(p Object) bool {
	return p != 0 && r.objClass(p) == ClassObject && r.objValn(p) == 0
}

type genIterationCache struct {
	from       Object
	cell       *protoCell
	next, iter ownProp
}

// holds reports whether an object that inherits from c.from still inherits
// next and %IteratorPrototype%[Symbol.iterator] where c found them.
func (c *genIterationCache) holds(r *Runtime, next Object) bool {
	if !c.cell.valid {
		return false
	}
	n, i := r.head(c.next.o), r.head(c.iter.o)
	return uint32(c.next.i) < r.refs.PropsLen(n) && uint32(c.iter.i) < r.refs.PropsLen(i) &&
		r.headVal(n, c.next.i).isObjPtr(next) && r.headVal(i, c.iter.i).isObjPtr(r.genIterFn)
}

// copyDataProps implements object spread, copying own enumerable properties.
//
// It reads through getters rather than copying descriptors, which is what makes
// {...obj} produce plain data properties even when the source has accessors.
func (r *Runtime) copyDataProps(target Object, src Value) error {
	// A string spreads as its indexed characters.
	if src.IsString() {
		s := src.String()
		for i := 0; i < r.strLen(s); i++ {
			if err := r.tickAt(i); err != nil {
				return err
			}
			if err := r.defineOwnProp(target, r.atoms.indexAtom(uint32(i)),
				Str(r.unitString(s, i)), propDefault); err != nil {
				return err
			}
		}
		return nil
	}
	if !src.IsObject() {
		// A number or boolean has no own enumerable properties, so spreading
		// one contributes nothing rather than failing.
		return nil
	}
	o := src.Object()
	// A plain object of a layout objects share, whose enumerable properties
	// all hold data under string keys, has its keys, in order, and their
	// places with the layout: its values are read from there, with nothing
	// a getter could see.
	if c := r.shapeKeys(o); c != nil && c.copyable {
		// By the layout such a spread makes, into an empty literal; or the
		// room the definitions below need is reserved.
		if spreadShaped[struct{}](r, target, o, c) {
			return nil
		}
		for i, k := range c.atoms {
			if err := r.defineOwnProp(target, k, r.objVals(o)[c.slots[i]], propDefault); err != nil {
				return err
			}
		}
		return nil
	} else if c != nil && c.getters {
		return r.copyGetters(target, o, src, c)
	}
	if r.objHasRecord(o) {
		// An object with a record of its index keys: its names as a
		// plain object's, by the layout a spread makes of them, then its
		// indices, the record copied where the target has none. That the
		// names are defined before the indices no ordinary target sees.
		if c := r.recordNames(o); c != nil && c.copyable {
			if r.objClass(target) == ClassObject && r.objFlags(target)&objElemRecord == 0 {
				r.reserveProps(target, int(r.objValn(target))+len(c.atoms)+1)
			}
			if !spreadShaped[struct{}](r, target, o, c) {
				for i, k := range c.atoms {
					if err := r.defineOwnProp(target, k, r.objVals(o)[c.slots[i]], propDefault); err != nil {
						return err
					}
				}
			}
			return r.copyRecord(target, o)
		}
	}
	if r.dictObject(o) && r.objNoIndexKeys(o) && r.dictCopyable(o) {
		if r.objClass(target) == ClassObject && int(r.objValn(o)) > 1 {
			r.reserveProps(target, int(r.objValn(target))+int(r.objValn(o)))
		}
		for i, k := range r.objKeys(o) {
			if err := r.tickAt(i); err != nil {
				return err
			}
			if k.flags&propDeleted != 0 || k.flags&propEnumerable == 0 {
				continue
			}
			if err := r.defineOwnProp(target, k.key, r.objVals(o)[i], propDefault); err != nil {
				return err
			}
		}
		return nil
	}
	return r.copyKeyedProps(target, o, src)
}

// copyKeyedProps is copyDataProps of an object that is asked for its keys, and for each
// of them. It is a function of its own for its deferred call: with one, a function of
// more than some fifteen returns pays Go's slow way out of every call, those above too.
func (r *Runtime) copyKeyedProps(target, o Object, src Value) error {
	keys, err := r.ownKeysOf(o, true)
	if err != nil {
		return err
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.pinKeys(keys)
	if r.objClass(target) == ClassObject && len(keys) > 1 {
		r.reserveProps(target, int(r.objValn(target))+len(keys))
	}
	return r.copyKeys(target, o, src, keys)
}

// copyGetters is copyKeyedProps of a plain object o whose layout has its enumerable
// keys, c, all of them strings and some of them accessors: while o keeps the
// layout, a key is where the layout has it, with the layout's flags, and
// nothing is looked up on o. A getter may give o another -- by a key added,
// deleted or redefined -- and from there on the keys left, which are those that
// o had as the copy began, are looked up one by one.
func (r *Runtime) copyGetters(target, o Object, src Value, c *forInKeys) error {
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.pinKeys(c.atoms)
	if r.objClass(target) == ClassObject && len(c.atoms) > 1 {
		r.reserveProps(target, int(r.objValn(target))+len(c.atoms))
	}
	s := r.objShape(o)
	for i, k := range c.atoms {
		if r.objShape(o) != s {
			return r.copyKeys(target, o, src, c.atoms[i:])
		}
		if err := r.tick(); err != nil {
			return err
		}
		v := r.objVals(o)[c.slots[i]]
		if s.keys[c.slots[i]].flags&propAccessor != 0 {
			g, _, ok := r.accessorOf(v)
			if v = Undefined; ok && g != 0 {
				var err error
				if v, err = r.callScriptMethod(Obj(g), src, nil); err != nil {
					return err
				}
			}
		}
		if err := r.defineOwnProp(target, k, v, propDefault); err != nil {
			return err
		}
	}
	return nil
}

// copyKeys defines on target what o has under keys, which are held: those it has
// still, and which are enumerable.
func (r *Runtime) copyKeys(target, o Object, src Value, keys []Atom) error {
	for _, k := range keys {
		if err := r.tick(); err != nil {
			return err
		}
		enumerable, err := r.isEnumerable(o, k)
		if err != nil {
			return err
		}
		if !enumerable {
			continue
		}
		v, err := r.getProp(o, k, src)
		if err != nil {
			return err
		}
		if err := r.defineOwnProp(target, k, v, propDefault); err != nil {
			return err
		}
	}
	return nil
}

// objectRest builds the rest object of an object destructuring pattern: every
// own enumerable property of the source except those already bound.
func (r *Runtime) objectRest(src Value, excluded []Value) (Value, error) {
	if src.IsObject() {
		if out := restByLayout[struct{}](r, src.Object(), excluded); out != 0 {
			return Obj(out), nil
		}
		if out, ok := r.restShaped(src.Object(), excluded); ok {
			return Obj(out), nil
		}
	}
	out := r.newObj(r.proto.object, ClassObject)
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.heap.PinRef(heap.Ref(out))
	if src.IsNullish() {
		return Obj(out), nil
	}
	o, err := r.toObject(src)
	if err != nil {
		return Undefined, err
	}
	r.heap.PinRef(heap.Ref(o))

	skip := make(map[Atom]bool, len(excluded))
	for _, e := range excluded {
		k, err := r.toPropertyKey(e)
		if err != nil {
			return Undefined, err
		}
		r.heap.PinAtom(uint32(k))
		skip[k] = true
	}

	keys, err := r.ownKeysOf(o, true)
	if err != nil {
		return Undefined, err
	}
	r.pinKeys(keys)
	for _, k := range keys {
		if err := r.tick(); err != nil {
			return Undefined, err
		}
		if skip[k] {
			continue
		}
		enumerable, err := r.isEnumerable(o, k)
		if err != nil {
			return Undefined, err
		}
		if !enumerable {
			continue
		}
		v, err := r.getProp(o, k, src)
		if err != nil {
			return Undefined, err
		}
		if err := r.defineOwnProp(out, k, v, propDefault); err != nil {
			return Undefined, err
		}
	}
	return Obj(out), nil
}

// restShaped is objectRest of o, a plain object of a shared layout whose
// enumerable own keys are all data under string keys (shapeKeys), less the
// keys excluded, strings, which converting runs nothing: its values read
// where the layout has them, in its keys' order, each appended to the rest
// object, made with room for them all, with no key looked up on o and
// none asked whether it is enumerable -- or false, for objectRest to make.
// The layout it reaches is kept for the next (keepRest, restByLayout).
func (r *Runtime) restShaped(o Object, excluded []Value) (Object, bool) {
	c := r.shapeKeys(o)
	rec := r.objHasRecord(o)
	if rec {
		// Its names so, and its record's indices copied, less those
		// excluded.
		c = r.recordNames(o)
	}
	if c == nil || !c.copyable || len(excluded) > 8 {
		return 0, false
	}
	var skip [8]Atom
	for i, k := range excluded {
		if !k.IsString() {
			return 0, false
		}
		skip[i] = r.stringKey(k.String())
	}
	if !rec && r.objFlags(o)&objHasExt == 0 {
		if out := restByAtoms[struct{}](r, o, excluded, skip[:len(excluded)]); out != 0 {
			return out, true
		}
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.heap.PinRef(heap.Ref(o))
	out := r.newLiteralObject(r.proto.object, ClassObject, max(len(c.atoms)-len(excluded), 1))
	r.heap.PinRef(heap.Ref(out))
	for i, k := range c.atoms {
		if slices.Contains(skip[:len(excluded)], k) {
			continue
		}
		r.objAppendProp(out, Property{key: k, flags: propDefault, value: r.objVals(o)[c.slots[i]]})
	}
	if rec {
		if err := r.copyRecord(out, o); err != nil {
			return 0, false
		}
		for _, k := range skip[:len(excluded)] {
			if k.IsIndex() {
				r.recordDelete(out, k.Index())
			}
		}
	} else {
		keepRest[struct{}](r, o, out, c, excluded, skip[:len(excluded)])
	}
	return out, true
}

type argumentsData struct {
	mapped []upvalue
}

func (d *argumentsData) TracePayload(v *heap.Visitor) {
	if d == nil {
		return
	}
	for _, u := range d.mapped {
		if u != 0 {
			v.VisitRef(heap.Ref(u))
		}
	}
}

// newArgumentsObject materializes the arguments object for a call.
//
// In sloppy mode with a simple parameter list the object is mapped: its indices
// alias the parameters they were passed to, so that writing one is visible
// through the other. Strict mode and anything more elaborate than plain
// parameters get the unmapped form, where the elements are a snapshot.
//
// The aliases are the ordinary captured-binding cells, so they keep working
// after the call returns -- which they must, since the object can outlive it.
//
// Whoever is given a mapped object may keep it and write the parameters
// through it, or read them: f is marked so (letArgumentsOut).
func (r *Runtime) newArgumentsObject(f *frame) Object {
	o := r.newPrivateArguments(f)
	r.letArgumentsOut(f, o)
	return o
}

// letArgumentsOut marks f, whose arguments object o is given away, where o
// is mapped: f's parameters may be read and written through it from here
// on, by whoever has it, so that native code, which holds them as values,
// may not go on with the frame (jitArgumentsAliased). The mark is an open
// sentinel cell at the start of f.openUpvalues whose Aux32 points to its own
// Value slot (uint32(cell)+1), a valid cage address outside the value stack:
// it lives as long as f.openUpvalues does and goes with a suspended generator
// frame; closing a scope's registers leaves it because its slot lies outside
// the value stack; native and Go frame-return cell closing read Undefined from
// it and clear CellOpen without special cases. A function that makes the object
// as a value of its own has no native code, and its frame needs none.
func (r *Runtime) letArgumentsOut(f *frame, o Object) {
	if jitBuilt && r.objFlags(o)&objMappedArguments != 0 && !f.cl.fn.LetsArgumentsOut() && !r.argumentsAreOut(f) {
		if cell, err := r.heap.AllocOpenCell(heap.RefNull); err == nil {
			r.heap.CellHeader(cell).Aux32 = uint32(cell) + 1
			ups := append(f.openUpvalues, upvalue(cell))
			ups[0], ups[len(ups)-1] = ups[len(ups)-1], ups[0]
			f.openUpvalues = ups
		}
	}
}

// isArgumentsOutCell reports whether u is an open argumentsOut sentinel cell.
func (r *Runtime) isArgumentsOutCell(u upvalue) bool {
	if u == 0 {
		return false
	}
	ch := r.heap.CellHeader(heap.Ref(u))
	return ch.Aux16&heap.CellOpen != 0 && ch.Aux32 == uint32(u)+1
}

// argumentsAreOut reports whether f is marked (letArgumentsOut).
func (r *Runtime) argumentsAreOut(f *frame) bool {
	return len(f.openUpvalues) != 0 && r.isArgumentsOutCell(f.openUpvalues[0])
}

// readArguments is arguments[key] of f, whose arguments object o no one
// else has (newPrivateArguments) until a read is answered by more than the
// object's own plain element or nothing at all: a getter up its chain, or
// whatever else answers there, may be given it, so f is marked before the
// read. What converts the key runs before, with no way to the object. An
// index that aliases a parameter is the parameter's cell.
func (r *Runtime) readArguments(f *frame, o Object, key Value) (Value, error) {
	if r.objFlags(o)&objMappedArguments == 0 {
		return r.getIndexed(Obj(o), key)
	}
	if i := uint32(key.Number()); key.IsNumber() && float64(i) == key.Number() {
		if u := r.objArgumentBinding(o, i); u != 0 {
			return r.getUpval(u), nil
		}
		if es := r.objElems(o); uint(i) < uint(len(es)) && !isHole(es[i]) {
			return es[i], nil
		}
	}
	var n propertyName
	if err := r.toPropertyName(key, &n); err != nil {
		return Undefined, err
	}
	k, ok := r.keyFor(o, &n)
	if !ok {
		return Undefined, nil
	}
	if r.jitCounting() && !r.argumentsLack(o, k) {
		r.letArgumentsOut(f, o)
	}
	return r.getProp(o, k, Obj(o))
}

// argumentsLack reports whether neither o, an arguments object, nor
// anything up its chain has k, all of the chain ordinary objects, which
// nothing answers for.
func (r *Runtime) argumentsLack(o Object, k Atom) bool {
	for p := o; p != 0; p = r.objProto(p) {
		if p != o && r.objClass(p) != ClassObject || r.objFindOwn(p, k) >= 0 {
			return false
		}
		if k.IsIndex() {
			if _, ok := r.objGetElem(p, k.Index()); ok {
				return false
			}
		}
	}
	return true
}

// newPrivateArguments is newArgumentsObject of an object f alone has, one
// its reads of arguments[k] are made from (rsArgsIndex), until a getter
// (readArguments) or an apply (regApplyArgs) is given it.
func (r *Runtime) newPrivateArguments(f *frame) Object {
	r.EnterNoGC()
	defer r.LeaveNoGC()
	// Its length, callee and Symbol.iterator are carried in the object's own
	// allocation, rather than in a table grown as each is added, and so are
	// its first few elements.
	mapped := f.cl != nil && f.cl.fn.MappedArguments
	kind := 0
	if mapped {
		kind = 1
	}
	if s := r.argsLayouts[kind]; s != nil && s.proto == r.proto.object && (!mapped || f.callee != 0) {
		callee := r.throwTypeErrorPair
		if mapped {
			callee = Obj(f.callee)
		}
		o := r.newShapedLiteral(s, ClassArguments, 3)
		r.objSetElemsSlice(o, f.args)
		r.objAppendVal(o, Int(len(f.args)))
		r.objAppendVal(o, callee)
		r.objAppendVal(o, Obj(r.arrayValuesFn))
		if mapped {
			r.mapArguments(o, f)
		}
		return o
	}
	o := r.newShapedLiteral(r.rootFor(ClassArguments, r.proto.object), ClassArguments, 3)
	r.objSetElemsSlice(o, f.args)
	r.objSetOwnRaw(o, atomLength, Int(len(f.args)), propWritable|propConfigurable)
	if mapped {
		r.mapArguments(o, f)
	}
	switch {
	case !mapped:
		r.defineAccessor(o, atomCallee, r.throwTypeErrorFn, r.throwTypeErrorFn, 0)
	case f.callee != 0:
		r.objSetOwnRaw(o, atomCallee, Obj(f.callee), propWritable|propConfigurable)
	}
	r.objSetOwnRaw(o, r.atoms.internSymbol(r.wellKnown.iterator), Obj(r.arrayValuesFn), propWritable|propConfigurable)
	r.argsLayouts[kind] = markProgram(r.layoutShapeOf(o))
	return o
}

func (r *Runtime) layoutShapeOf(o Object) *shape {
	s := r.objShape(o)
	if int(r.objValn(o)) != 3 || s.n != 3 || s.unique && !s.loose || s.index != nil {
		return nil
	}
	if s.loose {
		s = &shape{proto: s.proto, loose: true, n: 3, keys: slices.Clone(s.keys[:3])}
	}
	return s
}

func (r *Runtime) mapArguments(o Object, f *frame) {
	fn := f.cl.fn
	n := fn.ParamCount
	if n > len(f.args) {
		n = len(f.args)
	}
	if n <= 0 {
		return
	}
	mapped := make([]upvalue, n)
	for i := n - 1; i >= 0; i-- {
		if !mapsArgument(fn, i) {
			continue
		}
		mapped[i] = r.captureLocal(f, i)
	}
	r.objSetData(o, &argumentsData{mapped: mapped})
	r.objAddFlags(o, objMappedArguments)
}

// mapsArgument reports whether index i of a mapped arguments object aliases
// its parameter: one that has a name, which no later parameter repeats.
func mapsArgument(fn *bytecode.Function, i int) bool {
	if i >= len(fn.Locals) || fn.Locals[i].Name == "" {
		return false
	}
	for j := i + 1; j < fn.ParamCount && j < len(fn.Locals); j++ {
		if fn.Locals[j].Name == fn.Locals[i].Name {
			return false
		}
	}
	return true
}

// completionKind says how a protected block finished, which a finally clause
// must reproduce after it runs.
type completionKind uint8

const (
	completionNormal completionKind = iota
	completionThrow
	completionReturn
)

// startForAwaitOf opens an async iterator over a value.
//
// Symbol.asyncIterator is preferred, but a plain iterable is accepted too: its
// values are awaited individually, which is what makes `for await` work over an
// array of promises.
func (r *Runtime) startForAwaitOf(v Value) (Value, error) {
	method, err := r.getValueProp(v, r.atoms.internSymbol(r.wellKnown.asyncIterator))
	if err != nil {
		return Undefined, err
	}
	// Only an absent Symbol.asyncIterator falls back to the synchronous
	// protocol. One that is present but not callable is a mistake rather than
	// an absence, and saying so here is what stops the sync iterator from
	// being called for an object that declared itself async.
	if method.IsNullish() {
		return r.startForOf(v)
	}
	if !r.isCallable(method) {
		return Undefined, r.throwTypeError("Symbol.asyncIterator is not a function")
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	if v.IsHeapRef() {
		r.heap.PinValue(v.HeapValue())
	}
	if method.IsHeapRef() {
		r.heap.PinValue(method.HeapValue())
	}
	iter, err := r.call(method, v, nil)
	if err != nil {
		return Undefined, err
	}
	if iter.IsHeapRef() {
		r.heap.PinValue(iter.HeapValue())
	}
	next, err := r.getValueProp(iter, atomNext)
	if err != nil {
		return Undefined, err
	}
	return r.newIterObject(iterState{iter: iter, next: next, asyncIter: true}), nil
}

// iterSend calls a cursor's next method with a value, which is what `yield*`
// needs: the value its own caller sent in has to reach the delegate, or a
// generator delegating to another cannot be driven at all.
//
// The raw iterator result is returned rather than an unpacked value, because
// the caller needs the done flag and the returned value separately.
func (r *Runtime) iterSend(cursor Value, sent Value, async bool) (Value, error) {
	st := r.cursorOf(cursor)
	if st == nil {
		return Undefined, r.throwTypeError("not an iterator")
	}
	if st.forIn {
		return Undefined, r.throwTypeError("cannot delegate to a property enumeration")
	}
	if st.arr != 0 {
		// A directly-walked array has no next to send to, and nothing to do
		// with the value that would have been sent.
		v, ok, err := r.iterNext(cursor)
		if err != nil {
			return Undefined, err
		}
		res := Obj(r.iterResult(v, !ok))
		if !async {
			return res, nil
		}
		return r.awaitIterResult(st, res)
	}
	res, err := r.call(st.next, st.iter, []Value{sent})
	if err != nil {
		return Undefined, err
	}
	if !async {
		return res, nil
	}
	return r.asyncResult(st, res), nil
}

// asyncResult turns what an iterator method returned into the promise the
// awaiting instruction that follows expects.
//
// An async iterator's result is awaited whole by the instruction that follows,
// whatever it is: `{value: promise}` from one of those yields the promise
// itself rather than what it settles to. A synchronous iterator's result is a
// plain object that needs no awaiting, but the value inside it does, so that
// one is rebuilt around a promise for the value.
func (r *Runtime) asyncResult(st *iterState, res Value) Value {
	if st.asyncIter {
		// Handed on as it is: the await that follows resolves it, and doing
		// that here as well would look up the promise's constructor twice.
		return res
	}
	out, err := r.awaitIterResult(st, res)
	if err != nil {
		p := r.newPromise()
		r.rejectPromise(p, r.thrownValue(err))
		return Obj(p)
	}
	return out
}

// asyncIterNext calls an async iterator's next method, returning the promise it
// produces. A synchronous iterator is wrapped so that both protocols can be
// driven by the same instruction sequence.
func (r *Runtime) asyncIterNext(cursor Value) (Value, error) {
	st := r.cursorOf(cursor)
	if st == nil {
		return Undefined, r.throwTypeError("not an iterator")
	}
	if st.forIn {
		return Undefined, r.throwTypeError("cannot iterate properties asynchronously")
	}
	if st.arr != 0 {
		// A directly-walked array has no next to call, so the plain result
		// object the rest of this needs is built here.
		v, ok, err := r.iterNext(cursor)
		if err != nil {
			return Undefined, err
		}
		return r.awaitIterResult(st, Obj(r.iterResult(v, !ok)))
	}
	res, err := r.call(st.next, st.iter, nil)
	if err != nil {
		return Undefined, err
	}
	return r.asyncResult(st, res), nil
}

// awaitIterResult turns a synchronous iterator's result into the promise a
// for-await loop expects.
//
// A synchronous iterator returns a plain result object, whose value must be
// awaited individually: `for await (const v of [1, promise])` yields the
// promise's value, not the promise. So the result is rebuilt around the settled
// value rather than merely wrapped.
func (r *Runtime) awaitIterResult(st *iterState, res Value) (Value, error) {
	// A synchronous iterator driven asynchronously still has to hand back a
	// result object. Anything else is a TypeError, which reaches the caller as
	// a rejection rather than a throw.
	if !res.IsObject() {
		return Undefined, r.throwTypeError("an iterator result must be an object")
	}
	done, err := r.getValueProp(res, atomDone)
	if err != nil {
		return Undefined, err
	}
	value, err := r.getValueProp(res, atomValue)
	if err != nil {
		return Undefined, err
	}
	isDone := r.Truthy(done)

	out := r.newPromise()
	stepObj := r.newObjExt(0, ClassObject, 0)
	r.objSetData(stepObj, &syncToAsyncStepData{out: out, st: st, isDone: isDone})
	onFulfilled, onRejected := r.newNativeFuncPairWith(1, 1,
		syncToAsyncFulfilledFn, syncToAsyncRejectedFn, Obj(stepObj))
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.heap.PinRef(heap.Ref(onFulfilled))
	r.heap.PinRef(heap.Ref(onRejected))
	wrapped, err := r.toPromiseErr(value)
	if err != nil {
		// The value could not even be wrapped -- reading its constructor
		// threw -- so the result is rejected here rather than through a
		// promise of its own: there is nothing left to wait for.
		if !isDone {
			st.done = true
			r.closeIterator(st.iter, err)
		}
		r.rejectPromise(out, r.thrownValue(err))
		return Obj(out), nil
	}
	r.promiseThen(wrapped, Obj(onFulfilled), Obj(onRejected))
	return Obj(out), nil
}

// iterStep advances a cursor for a destructuring pattern, reporting undefined
// once the iterator is exhausted.
//
// A pattern asks for as many values as it names, and a source with fewer simply
// leaves the rest undefined -- which is why this reports a value rather than
// whether there was one.
func (r *Runtime) iterStep(cursor Value) (Value, error) {
	v, ok, err := r.iterNext(cursor)
	if err != nil {
		return Undefined, err
	}
	if !ok {
		return Undefined, nil
	}
	return v, nil
}

// iterRest drains what is left of a cursor into a dense array, which is what a
// pattern's rest element binds.
func (r *Runtime) iterRest(cursor Value) (Value, error) {
	out := r.newObj(r.proto.array, ClassArray)
	for {
		v, ok, err := r.iterNext(cursor)
		if err != nil {
			return Undefined, err
		}
		if !ok {
			return Obj(out), nil
		}
		if err := r.appendResult(out, v); err != nil {
			return Undefined, err
		}
	}
}

// iterCloseNormal closes a destructuring pattern's cursor once the pattern is
// done with it.
//
// A pattern that stopped short of the end tells the iterator so, and unlike a
// close during an abrupt completion this one has nothing else in flight: a
// failure in the return method is the result. So is a return method that hands
// back something other than an object, which is the one place the protocol
// checks that.
//
// st is cursor's state, as cursorOf has just given it to the instruction that
// closes: cursorOf is what finds a cursor that was given back, and no script has
// run since that could have given this one back.
func (r *Runtime) iterCloseNormal(cursor Value, st *iterState) error {
	if st == nil || st.forIn || st.done || st.arr != 0 && !r.unwalkToClose(cursor, st) {
		return nil
	}
	st.done = true
	ret, err := r.getValueProp(st.iter, atomReturn)
	if err != nil {
		return err
	}
	// An iterator without a return method simply ends; one whose return is
	// neither absent nor callable is a TypeError, which is what looking a
	// method up means.
	if ret.IsUndefined() || ret.IsNull() {
		return nil
	}
	if !ret.isObjPtr(r.genReturnFn) && !r.isCallable(ret) {
		return r.throwTypeError("the iterator's return method is not callable")
	}
	obj, err := r.iterReturn(ret, st.iter)
	if err != nil {
		return err
	}
	if !obj {
		return r.throwReturnResult()
	}
	return nil
}

// throwReturnResult is the TypeError of an iterator's return method that
// returned no object.
func (r *Runtime) throwReturnResult() error {
	return r.throwTypeError("the iterator's return method must return an object")
}

// closeCursor closes the cursor v, a loop's or a pattern's left before its
// end, which is then the next cursor's to take. cur is v's state, of cursorOf and
// of this instruction, as iterCloseNormal's is.
func (r *Runtime) closeCursor(v Value, cur *iterState) error {
	err := r.iterCloseNormal(v, cur)
	if cur != nil && err == nil {
		cur.released = true
	}
	return err
}

// iterReturn calls ret, iter's return method, as a close calls it, and
// reports whether it handed back an object. %GeneratorPrototype%.return of
// this realm, on a generator, is applied directly, in its frame, without
// the result object it would make, which a close does not read: it is an
// object.
func (r *Runtime) iterReturn(ret, iter Value) (bool, error) {
	if n := r.genReturnFn; n != 0 && ret.isObjPtr(n) && iter.IsObject() {
		if it := iter.Object(); r.objClass(it) == ClassGenerator {
			if g := r.genOf(it); g != nil {
				if err := r.pushNativeFrame(n, iter, nil, Undefined); err != nil {
					return false, err
				}
				_, err := r.resumeFull(g, Undefined, resumeReturn)
				r.frameDepth--
				return err == nil, err
			}
		}
	}
	res, err := r.call(ret, iter, nil)
	return res.IsObject(), err
}

// unwalk makes st, an array walked in place (iterState's arr), the
// iterator the walk stands for -- an Array Iterator where the walk had got
// to, stepped through its next from then on -- for what the protocol asks
// of an iterator that the walk does not answer: a close, which looks up
// its return method, or a delegation's throw or return. cursor is st's
// object.
func (r *Runtime) unwalk(cursor Value, st *iterState) {
	d := &arrayIterData{a: arrayLike{r: r, o: st.arr}, kind: iterValues, i: int64(st.idx)}
	iter := r.newObjWith(r.proto.arrayIter, ClassIterator, objExtensible, d, unsafe.Sizeof(*d))
	st.iter, st.next, st.arr = Obj(iter), Obj(r.arrayIterNextFn), 0
	r.heap.ObjectBarrier(heap.Ref(cursor.Object()))
}

// unwalkToClose reports whether closing st, an array walked in place left
// before its end, runs anything, and if so unwalks it for the protocol to
// close: the iterator's return method is looked up, as IteratorClose looks
// it up, and %ArrayIteratorPrototype% or what it inherits from may have
// one a script gave it, which is called -- with the iterator, where the
// walk had got to -- as V8 calls one.
func (r *Runtime) unwalkToClose(cursor Value, st *iterState) bool {
	if r.arrayIterNoReturn() {
		return false
	}
	r.unwalk(cursor, st)
	return true
}

// arrayIterNoReturn reports whether nothing up %ArrayIteratorPrototype%'s
// chain has a return method, nor could be asked for one without running
// anything -- a proxy's trap, an exotic object's lookup. Once found, the
// answer is kept as long as the chain's validity cell (protoCell) is
// valid, which a change of any object on it ends, as V8's load of a
// property nothing has is kept by its prototype chain's validity cell
// (arrayIterCell), which native code checks too.
func (r *Runtime) arrayIterNoReturn() bool {
	if c := r.arrayIterCell; c != nil && c.valid {
		return true
	}
	r.arrayIterCell = nil
	for o := r.proto.arrayIter; o != 0; o = r.objProto(o) {
		if !shapeClass(r.objClass(o)) || r.objSynthesizes(o, atomReturn) || r.objFindOwn(o, atomReturn) >= 0 {
			return false
		}
	}
	r.arrayIterCell = r.chainCell(r.proto.arrayIter)
	return true
}

// iterResume drives one step of a `yield*`.
//
// How the outer generator was resumed decides which of the delegate's methods
// is called: next for an ordinary resumption, throw for an injected exception,
// return for a forced return. A delegate that has no throw is closed and the
// delegation fails, since there is no way to deliver the exception; one that
// has no return simply ends, which is what lets `yield*` work over an iterator
// that never expected to be abandoned. Either method is absent only when it
// is undefined or null; any other value that cannot be called is a TypeError,
// and the delegate is left as it is.
//
// The bool reports that the delegation ended with a return the delegate could
// not take, which the outer generator turns into a return of its own.
func (r *Runtime) iterResume(cursor Value, sent Value, mode resumeMode,
	async bool) (Value, bool, error) {
	st := r.cursorOf(cursor)
	if st == nil {
		return Undefined, false, r.throwTypeError("not an iterator")
	}
	st.delegation = true
	switch mode {
	case resumeThrow:
		if st.arr != 0 {
			// The array's iterator, whose throw and return methods are
			// looked up as any delegate's: none of the intrinsics gives it
			// either, but a script may have.
			r.unwalk(cursor, st)
		}
		method, err := r.getValueProp(st.iter, r.atoms.intern("throw"))
		if err != nil {
			return Undefined, false, err
		}
		if !method.IsNullish() && !r.isCallable(method) {
			// GetMethod: a throw that is there must be callable, and the
			// delegate is not closed for one that is not.
			return Undefined, false, r.throwTypeError(
				"the iterator's throw is not a function")
		}
		if method.IsNullish() {
			// The delegate is told the delegation is over before the failure
			// is reported, which is what gives a generator its finally -- and
			// a failure there is what the delegation fails with, since the
			// TypeError has not been raised yet.
			st.done = true
			if err := r.closeIteratorErr(st.iter); err != nil {
				return Undefined, false, err
			}
			return Undefined, false, r.throwTypeError(
				"the delegate has no throw method")
		}
		res, err := r.call(method, st.iter, []Value{sent})
		if err != nil {
			return Undefined, false, err
		}
		return r.delegateResult(st, res, async)

	case resumeReturn:
		if st.arr != 0 {
			r.unwalk(cursor, st)
		}
		method, err := r.getValueProp(st.iter, atomReturn)
		if err != nil {
			return Undefined, false, err
		}
		if method.IsNullish() {
			return sent, true, nil
		}
		if !r.isCallable(method) {
			// GetMethod: only undefined and null are no return at all.
			return Undefined, false, r.throwTypeError(
				"the iterator's return is not a function")
		}
		res, err := r.call(method, st.iter, []Value{sent})
		if err != nil {
			return Undefined, false, err
		}
		out, _, err := r.delegateResult(st, res, async)
		if err != nil {
			return Undefined, false, err
		}
		if async {
			// The result is a promise; whether it says done is only known once
			// it settles, so the instruction that reads it afterwards decides,
			// which is why it is told what kind of resumption this was.
			return out, false, nil
		}
		if !out.IsObject() {
			return Undefined, false, r.throwTypeError(
				"an iterator result must be an object")
		}
		done, err := r.getValueProp(out, atomDone)
		if err != nil {
			return Undefined, false, err
		}
		if r.Truthy(done) {
			v, err := r.getValueProp(out, atomValue)
			return v, true, err
		}
		return out, false, nil
	}
	res, err := r.iterSend(cursor, sent, async)
	return res, false, err
}

// delegateResult checks what a delegate's method handed back.
func (r *Runtime) delegateResult(st *iterState, res Value, async bool) (Value, bool, error) {
	if async {
		return r.asyncResult(st, res), false, nil
	}
	if !res.IsObject() {
		return Undefined, false, r.throwTypeError("an iterator result must be an object")
	}
	return res, false, nil
}

// dictCopyable reports whether a spread copies dictionary object o's table
// as it is (copyDataProps): no key of it a symbol, an array index or
// private, and no property an accessor.
func (r *Runtime) dictCopyable(o Object) bool {
	for _, k := range r.objKeys(o) {
		if k.flags&propDeleted != 0 {
			continue
		}
		if k.flags&(propAccessor|propPrivate) != 0 || r.atoms.IsSymbol(k.key) {
			return false
		}
		if _, isIndex := r.atoms.arrayIndex(k.key); isIndex {
			return false
		}
	}
	return true
}

// canReadDense reports whether d's next element may be read from the
// array's dense storage without next's frame: a values iterator not yet
// done, nothing metering, the frame limit not reached and no interrupt due
// within the two ticks the step charges (advanceDense) -- the call of next
// and the indexed read, which a present element answers without a getter.
// The caller still asks arrayLike.dense, which declines a hole, an index
// past the storage and anything but an array.
func (d *arrayIterData) canReadDense(r *Runtime) bool {
	return d.kind == iterValues && !d.done && r.meter == nil && r.frameDepth < r.maxFrames && r.interruptCounter > 2
}

// advanceDense is the step past a dense element canReadDense allowed:
// next's call and the read charged, the position moved on.
func (d *arrayIterData) advanceDense(r *Runtime) {
	r.interruptCounter -= 2
	d.i++
}

type syncToAsyncStepData struct {
	out    Object
	st     *iterState
	isDone bool
}

func syncToAsyncFulfilledFn(rt *Runtime, _ Value, a []Value) (Value, error) {
	d := rt.objData(rt.capture(0).Object()).(*syncToAsyncStepData)
	rt.resolvePromise(d.out, Obj(rt.iterResult(arg(a, 0), d.isDone)))
	return Undefined, nil
}

func syncToAsyncRejectedFn(rt *Runtime, _ Value, a []Value) (Value, error) {
	d := rt.objData(rt.capture(0).Object()).(*syncToAsyncStepData)
	// A synchronous iterator that produced a rejected promise is done with:
	// the loop will never ask it for another value, so it is closed here
	// rather than left for the unwinding to reach.
	if !d.isDone {
		d.st.done = true
		rt.closeIterator(d.st.iter, nil)
	}
	rt.rejectPromise(d.out, arg(a, 0))
	return Undefined, nil
}
