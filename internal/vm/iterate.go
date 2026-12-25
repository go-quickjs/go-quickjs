package vm

import (
	"math/bits"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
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
	arr *Object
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
	// released marks an array's cursor whose loop or pattern has closed
	// it (iter_close), which reads it no more: the next cursor over an
	// array takes it (arrCursor). It follows done, where native code's
	// close writes it (abi.IterReleased).
	released bool

	// mapStep marks a Map or Set iterator with the intrinsic next,
	// checked by regStepNext. Neither field of the pair changes.
	mapStep bool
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
	obj   *Object
	// shape is obj's shape when the keys are its own and came from its
	// shape's cache, or are its names after a record's indices (rec):
	// while obj keeps it, nothing has been deleted from it.
	shape *shape
	// indexKeys is, for an array whose keys were its elements 0 to
	// indexKeys-1 and nothing else, how many there were: they are walked
	// by index rather than snapshot (see startForIn).
	indexKeys int
	// rec is obj's record of its index keys where the first recKeys keys
	// are its indices (ordelems.go): one is still obj's while rec has it,
	// whatever shape obj has, and the keys after them are its layout's
	// names, still its own while obj keeps shape. recAt is the offset in
	// obj's table of the value the record is in while obj keeps shape.
	// Where obj's record is of one word (ordelems_word.go), rec is nil, and
	// an index is still obj's while that word has its bit.
	rec     *ordElems
	recKeys int
	recAt   int
	// recWord is, of a record of one word, the word it was when the keys
	// were made: while obj keeps shape and the word at recAt is still it,
	// every index of the record is still obj's. Of an ordElems record it is
	// 0, which the record's slot, holding its tag, never is.
	recWord uint64
	// layoutEnd is where the keys a step walks as a layout's names, with
	// nothing more asked of each, end: len(keys) where none is a record's
	// index (indexKeys for an array's), so that a step there is the end;
	// -1 where some are, whose step asks which kind each key is, and is
	// never there (startForIn).
	layoutEnd int
}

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
	io := &iterObject{Object: Object{class: ClassCursor}, st: st}
	return Obj(&io.Object)
}

// iterObject is a cursor's object and the cursor, made together. Nothing
// but the VM reaches a cursor -- it lives on the operand stack -- so the
// object has neither an ext nor room for properties: it is not extensible,
// and its class has no root layout (ClassCursor).
type iterObject struct {
	Object
	st iterState
}

// newForInObject is newIterObject for a for-in's cursor over in, done
// where there is nothing to walk: the object, the cursor and the snapshot
// are one allocation, or the last loop's, which has finished (forInCursor).
//
//go:noinline
func (r *Runtime) newForInObject(in *forInState, done bool) Value {
	fo := r.forInLast
	if fo == nil || !fo.st.done || done {
		return forInCursor[struct{}](r, in, done)
	}
	fo.st.done, fo.st.idx = false, 0
	forInAgain[struct{}](fo, in)
	return Obj(&fo.Object)
}

// forInObject is a for-in's cursor's object, the cursor and its snapshot,
// made together: an iterObject, the snapshot after it.
type forInObject struct {
	iterObject
	in forInState
}

// forInOf is the snapshot of st, a for-in's cursor (st.forIn), which
// follows it in its forInObject.
func (st *iterState) forInOf() *forInState {
	return &(*forInObject)(unsafe.Add(unsafe.Pointer(st), -int(unsafe.Offsetof(iterObject{}.st)))).in
}

// cursorOf recovers the cursor from a stack slot: a ClassCursor object's
// state, which follows it in its iterObject.
func cursorOf(v Value) *iterState {
	if v.IsObject() {
		if o := v.Object(); o.class == ClassCursor {
			return &(*iterObject)(unsafe.Pointer(o)).st
		}
	}
	return nil
}

// startForIn snapshots the enumerable string keys of a value.
//
// The prototype chain is included, and a key shadowed by a nearer object is
// reported once, at the position where it is first found.
func (r *Runtime) startForIn(v Value) (Value, error) {
	st := &forInState{}
	// null and undefined are not an error here: the loop simply runs zero
	// times, which is one of the few places JavaScript is forgiving.
	if v.IsNullish() {
		return r.newForInObject(st, true), nil
	}
	o, err := r.toObject(v)
	if err != nil {
		return Undefined, err
	}
	// The object's layout is read below (shapeKeys): one a sweep dropped
	// is taken back first. A primitive's wrapper is new, of a layout the
	// realm keeps.
	o.undrop()

	st.obj = o
	// The walk ends at the last object up the chain that could add a key.
	// Beyond it are objects with nothing enumerable -- Array.prototype and
	// Object.prototype are -- whose keys could only shadow keys that nothing
	// further up adds. When that is the object itself, its own keys are
	// distinct and none needs remembering.
	last := o
	if !protosNoEnum[struct{}](r, o) {
		for cur := o.proto(); cur != nil; cur = cur.proto() {
			if !noEnumerableKeys(cur) {
				last = cur
			}
		}
	}
	// A plain object whose keys are all its own, of a layout objects share,
	// has the keys its layout has, made once for every loop over an object
	// of that layout.
	if last == o {
		if c := r.shapeKeys(o); c != nil {
			st.keys, st.atoms, st.shape = c.keys, unsafe.SliceData(c.atoms), o.shape
			st.layoutEnd = len(c.keys)
			return r.newForInObject(st, false), nil
		}
		// An ordinary object of a shared layout with a record of its index
		// keys of one word, whose keys the runtime kept from the last such
		// loop for its layout and the word its record still is (dictKeys,
		// recordForInAt), at the place the cache says: those keys, with
		// nothing more asked, as the JIT's forInStart takes them.
		if o.flags&objElemRecord != 0 {
			if d := &r.dictKeys; d.word && d.n > 0 && d.at >= 0 && d.shape == o.shape && !o.shape.unique &&
				wordBits((*Value)(unsafe.Add(unsafe.Pointer(o.valp), d.at))) == d.bits {
				st.keys, st.atoms, st.shape = d.keys.keys, unsafe.SliceData(d.keys.atoms), o.shape
				st.recWord, st.recKeys, st.recAt, st.layoutEnd = d.bits, d.n, d.at, -1
				return r.newForInObject(st, false), nil
			}
		}
		// An array whose keys are its elements and nothing else -- dense,
		// with no holes and no enumerable property of its own besides --
		// has the keys 0 to its length less one, which need no snapshot:
		// each is made when it is visited, and visited if it is still
		// there, as a snapshot's would be.
		if n, ok := elemKeysOnly(o); ok {
			st.indexKeys = n
			// The walk's end is past them, where a step after the last
			// index ends it (layoutEnd).
			st.layoutEnd = n
			return r.newForInObject(st, false), nil
		}
		// An ordinary object with a record of its index keys: those, then
		// its names, each made a key once for the loop, and walked as a
		// layout's keys are while the record has each index.
		if o.hasRecord() {
			v := o.recordSlot()
			if c, s := r.recordForInAt(o, v); c != nil {
				// Of no layout kept, a shape no object has: each key's
				// step compares it without asking whether there is one.
				if s == nil {
					s = noShape
				}
				st.keys, st.atoms, st.shape = c.keys, unsafe.SliceData(c.atoms), s
				// A step asks a record of one word's word at recAt first; an
				// ordElems record's slot holds its tag there, which no
				// recWord of 0 is, and the step goes on to the record.
				st.recAt = int(uintptr(unsafe.Pointer(v)) - uintptr(unsafe.Pointer(o.valp)))
				if !recordWord(v) {
					st.rec = (*ordElems)(v.ref)
					st.recKeys = int(st.rec.n)
				} else {
					st.recWord = wordBits(v)
					st.recKeys = bits.OnesCount64(st.recWord)
				}
				// Each step past layoutEnd asks which kind its key is.
				st.layoutEnd = -1
				if st.recKeys == 0 {
					st.layoutEnd = len(c.keys)
				}
				return r.newForInObject(st, false), nil
			}
		}
		// A plain object of no layout objects share -- a dictionary, used
		// as a map -- whose keys are all strings: its enumerable keys are
		// its table's, in order, each asked of its flags where it is,
		// rather than listed, then each looked up again.
		if o.class == ClassObject && len(o.elemsOf()) == 0 && proxyOf(o) == nil {
			if c, s := dictForIn[struct{}](r, o); c != nil {
				st.keys, st.atoms, st.shape = c.keys, unsafe.SliceData(c.atoms), s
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
	var atoms []Atom
	var seen map[Atom]bool
	if last != o {
		seen = make(map[Atom]bool)
	}
	for cur := o; ; cur = cur.proto() {
		keys, err := r.ownKeysOf(cur, false)
		if err != nil {
			return Undefined, err
		}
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
			st.keys = append(st.keys, Str(r.keyString(k)))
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
func (r *Runtime) tableKeys(o *Object) (forInKeys, bool) {
	if o.flags&objElemRecord != 0 {
		// Index keys, in its record (ordelems.go).
		return forInKeys{}, false
	}
	ks := o.keys()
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

// shapeKeys is the enumerable own string keys of a plain object of a layout
// objects share, as strings and as atoms, or nil for any other object. They
// are its layout's -- its keys, their order and which are enumerable -- so
// they are made the first time they are asked for and kept with the layout.
// An object with elements has keys of those as well, and is not one, nor
// one with a record of its index keys (ordelems.go), which its layout does
// not say.
func (r *Runtime) shapeKeys(o *Object) *forInKeys {
	s := o.shape
	if o.class != ClassObject || o.hasIndexed() || s == nil || s.unique {
		return nil
	}
	if sd := s.side; sd == nil || sd.forIn == nil {
		c := &forInKeys{copyable: true}
		for _, k := range o.ownKeys(false, r.atoms) {
			if i := o.findOwn(k); i >= 0 && o.shape.keys[i].flags&(propEnumerable|propPrivate|propDeleted) == propEnumerable {
				c.keys = append(c.keys, Str(r.keyString(k)))
				c.atoms = append(c.atoms, k)
				c.slots = append(c.slots, i)
				if o.shape.keys[i].flags&propAccessor != 0 {
					c.copyable = false
				}
			}
		}
		for _, p := range o.keys() {
			if p.flags&(propEnumerable|propPrivate|propDeleted) == propEnumerable && r.atoms.IsSymbol(p.key) {
				c.copyable = false
			}
		}
		keepForIn[struct{}](s, c)
	}
	return s.side.forIn
}

// elemKeysOnly reports whether an array's keys are its dense elements and
// nothing else, and how many there are: it has no holes and no index stored
// elsewhere, and no enumerable property of its own besides.
func elemKeysOnly(o *Object) (int, bool) {
	if o.class != ClassArray || o.flags&objHasSparseElements != 0 {
		return 0, false
	}
	for _, p := range o.keys() {
		if p.flags&(propEnumerable|propDeleted) == propEnumerable {
			return 0, false
		}
	}
	for i := range o.elemsOf() {
		if holeAt(&o.extOf().elems[i]) {
			return 0, false
		}
	}
	return len(o.elemsOf()), true
}

// noEnumerableKeys reports whether an object has no enumerable own string key,
// as an ordinary object or array that only stores its properties answers
// without being asked: one whose keys are synthesized, or a proxy, which would
// see itself asked, are not looked at.
func noEnumerableKeys(o *Object) bool {
	if o.class != ClassObject && o.class != ClassArray || o.hasIndexed() || proxyOf(o) != nil {
		return false
	}
	for _, p := range o.keys() {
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
		if o.class == ClassArray && o.flags&objHasSparseElements == 0 &&
			r.usesIntrinsicArrayIterator(o) {
			return arrCursor[struct{}](r, o), nil
		}
		// A generator whose iterator method and next are the intrinsics,
		// inherited through ordinary objects, is its own iterator, and
		// that next is what the loop calls: nothing could see them looked
		// up, or the iterator method called.
		if o.class == ClassGenerator {
			if next := r.generatorIteration(o); next != nil {
				return genCursor(r, o, next), nil
			}
		}
	}
	method, err := r.getValueProp(v, r.atoms.internSymbol(r.wellKnown.iterator))
	if err != nil {
		return Undefined, err
	}
	if !isCallable(method) {
		return Undefined, r.throwTypeError("%s is not iterable", r.describe(v))
	}
	iter, err := r.call(method, v, nil)
	if err != nil {
		return Undefined, err
	}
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
	st := cursorOf(cursor)
	if st == nil || st.done {
		return Undefined, false, nil
	}

	if st.arr != nil {
		// The walk goes to the array's length, as the iterator's does, not
		// to the end of its dense storage: freezing an array, or writing far
		// past its end, moves elements out of it.
		if st.idx >= int(st.arr.arrayLength()) {
			st.done = true
			return Undefined, false, nil
		}
		i := st.idx
		st.idx++
		if i < len(st.arr.elemsOf()) {
			if v := st.arr.elemsOf()[i]; !isHole(v) {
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
			if o := in.obj; i < len(o.elemsOf()) && !holeAt(&o.extOf().elems[i]) {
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
		// A key deleted since the snapshot was taken is skipped: the loop body
		// may have removed it, and what is gone is not visited.
		for st.idx < len(in.keys) {
			k, key := in.keys[st.idx], in.keyAtoms()[st.idx]
			rec := st.idx < in.recKeys
			st.idx++
			if rec && (in.rec != nil && in.rec.has(key.Index()) ||
				in.rec == nil && in.obj.hasRecord() && in.obj.recHas(key.Index())) {
				return k, true, nil
			}
			if in.obj != nil && (rec || in.shape == nil || in.obj.shape != in.shape) {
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
	if gn := r.genNextFn; gn != nil && next.ref == unsafe.Pointer(gn) && iter.IsObject() {
		// A generator's next of this realm, which is the one next whose
		// identity says so, found first: a loop over a generator steps
		// it at every value.
		if it := iter.Object(); it.class == ClassGenerator {
			if g := genOf(it); g != nil {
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
				f.native = gn.fn().name
				f.this = iter
				f.newTarget = Undefined
				f.callee = gn
				f.args = nil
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
		if fd := n.fn(); fd != nil && fd.iterNext != 0 && (fd.realm == nil || fd.realm == r.Realm) {
			switch fd.iterNext {
			case iterNextMap:
				if d, ok := it.dataOf().(*mapIterData); ok {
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
				if d, ok := it.dataOf().(*arrayIterData); ok {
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
				if it.class == ClassIteratorHelper {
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
	if done.Truthy() {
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
	st := cursorOf(cursor)
	if st == nil || st.forIn || st.done || st.arr != nil && !r.unwalkToClose(st) {
		return
	}
	st.done = true
	r.closeIterator(st.iter)
}

// spreadInto appends the elements of an iterable to an array.
func (r *Runtime) spreadInto(arr *Object, src Value) error {
	// What the spread adds is charged to the memory limit: spreading an
	// array into itself, twice, doubles it in one step.
	before := cap(arr.elemsOf())
	// A plain dense array is copied directly, skipping the protocol entirely.
	// This is by far the common case and avoids allocating an iterator and a
	// result object per element.
	if els, ok := r.plainDenseElems(src); ok {
		arr.extOf().elems = append(arr.elemsOf(), els...)
	} else if err := r.iterate(src, func(v Value) error {
		arr.extOf().elems = append(arr.elemsOf(), v)
		return nil
	}); err != nil {
		return err
	}
	if r.meter != nil {
		return r.chargeGrowth(arr, int64(cap(arr.elemsOf())-before)*valueSize)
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
	if !o.IsArray() || o.flags&objHasSparseElements != 0 || !r.usesIntrinsicArrayIterator(o) {
		return nil, false
	}
	// Shared literal storage contains constants at every index. A write
	// that could introduce a hole detaches the array first.
	elems := o.elemsOf()
	if o.flags&objSharedElems == 0 {
		for _, el := range elems {
			if isHole(el) {
				return nil, false
			}
		}
	}
	return elems, true
}

// usesIntrinsicArrayIterator reports whether an array still iterates the way
// Array.prototype does.
//
// Anything else -- a replaced %ArrayIteratorPrototype%.next, an own
// Symbol.iterator, a replaced one on the prototype, or none at all, which `delete Array.prototype[Symbol.iterator]` leaves -- means
// the fast path would answer differently from the protocol. The last case is
// the one that matters most: without an iterator, destructuring an array is a
// TypeError, and a fast path that skipped the lookup would quietly succeed.
func (r *Runtime) usesIntrinsicArrayIterator(o *Object) bool {
	key := r.atoms.internSymbol(r.wellKnown.iterator)
	if o.class == ClassArray && o.valn == 0 && o.proto() == r.proto.array &&
		intrinsicSlot(r.proto.array, r.arrayIteratorSlot, key, r.arrayValuesFn) &&
		intrinsicSlot(r.proto.arrayIter, r.arrayNextSlot, atomNext, r.arrayIterNextFn) {
		return true
	}
	// The iterator's next is called for each element, so a replaced one is
	// as much a different way of iterating as a replaced Symbol.iterator.
	if p := r.proto.arrayIter.getOwn(atomNext); !p.ok() || p.isAccessor() ||
		!p.value().IsObject() || p.value().Object() != r.arrayIterNextFn {
		return false
	}
	for cur := o; cur != nil; cur = cur.proto() {
		if cur.class == ClassProxy {
			return false
		}
		if p := cur.getOwn(key); p.ok() {
			return !p.isAccessor() && p.value().IsObject() &&
				p.value().Object() == r.arrayValuesFn
		}
	}
	return false
}

// intrinsicSlot checks the original slot directly. Deleting, replacing
// or redefining a method is observable even if its slot number survives.
func intrinsicSlot(o *Object, i int32, key Atom, fn *Object) bool {
	if uint32(i) >= o.valn {
		return false
	}
	k := o.shape.keys[i]
	return k.key == key && k.flags&(propDeleted|propAccessor|propPrivate) == 0 && o.valAt(int(i)).sameBits(Obj(fn))
}

// generatorIteration is the next method a for-of loop over the generator o
// calls, where looking it up and calling o's Symbol.iterator would find
// this realm's intrinsics: o and the objects it inherits from up to where
// both are found are ordinary, and each is found as a data property. It is
// nil anywhere else, which is left to the protocol.
func (r *Runtime) generatorIteration(o *Object) *Object {
	if r.genNextFn == nil {
		return nil
	}
	if c := &r.genIteration; c.from != nil && o.valn == 0 && emptyPrototype(o.proto()) && o.proto().proto() == c.from && c.holds(r) {
		return r.genNextFn
	}
	iterKey := r.atoms.internSymbol(r.wellKnown.iterator)
	iter, next := ownProp{i: -1}, ownProp{i: -1}
	for cur := o; cur != nil && (!iter.ok() || !next.ok()); cur = cur.proto() {
		if cur.class != ClassObject && cur.class != ClassGenerator {
			return nil
		}
		if !iter.ok() {
			iter = cur.getOwn(iterKey)
		}
		if !next.ok() {
			next = cur.getOwn(atomNext)
		}
	}
	if !iter.ok() || !next.ok() || iter.flags()&(propAccessor|propPrivate|propDeleted) != 0 ||
		next.flags()&(propAccessor|propPrivate|propDeleted) != 0 ||
		!iter.value().IsObject() || iter.value().Object() != r.genIterFn ||
		!next.value().IsObject() || next.value().Object() != r.genNextFn {
		return nil
	}
	if o.valn == 0 && emptyPrototype(o.proto()) && o.proto().proto() != nil {
		// A generator with no property of its own, whose prototype -- its
		// function's prototype property, one for every function -- has none
		// either, finds what any such generator whose prototype's is the
		// same object finds, while the chain from that object keeps its
		// layout (chainCell) and the two properties their values. The cell
		// is that object's, %GeneratorPrototype%'s, made once, not one for
		// each function's prototype, which would register each with it.
		if cell := r.chainCell(o.proto().proto()); cell != nil {
			r.genIteration = genIterationCache{from: o.proto().proto(), cell: cell, next: next, iter: iter}
		}
	}
	return r.genNextFn
}

// emptyPrototype reports whether p is an ordinary object with no property
// of its own, which a walk up a chain for one passes through.
func emptyPrototype(p *Object) bool {
	return p != nil && p.class == ClassObject && p.valn == 0
}

// genIterationCache is what generatorIteration found the intrinsic next
// and Symbol.iterator on, up from from, for a generator with no property
// of its own, whose prototype has none: the chain's validity cell, and
// where on it each was found. A change of any object's layout on the chain
// -- a property added, deleted or made an accessor, a prototype replaced
// -- ends it, and a value replaced is seen where it is.
type genIterationCache struct {
	from       *Object
	cell       *protoCell
	next, iter ownProp
}

// holds reports whether what c found is still so.
func (c *genIterationCache) holds(r *Runtime) bool {
	if !c.cell.valid {
		return false
	}
	n, i := c.next, c.iter
	return uint32(n.i) < n.o.valn && uint32(i.i) < i.o.valn &&
		n.o.valAt(int(n.i)).ref == unsafe.Pointer(r.genNextFn) && i.o.valAt(int(i.i)).ref == unsafe.Pointer(r.genIterFn)
}

// copyDataProps implements object spread, copying own enumerable properties.
//
// It reads through getters rather than copying descriptors, which is what makes
// {...obj} produce plain data properties even when the source has accessors.
func (r *Runtime) copyDataProps(target *Object, src Value) error {
	// A string spreads as its indexed characters.
	if src.IsString() {
		s := src.String()
		for i := 0; i < s.Len(); i++ {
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
			if err := r.defineOwnProp(target, k, o.vals()[c.slots[i]], propDefault); err != nil {
				return err
			}
		}
		return nil
	}
	if o.hasRecord() {
		// An object with a record of its index keys: its names as a
		// plain object's, by the layout a spread makes of them, then its
		// indices, the record copied where the target has none. That the
		// names are defined before the indices no ordinary target sees.
		if c := r.recordNames(o); c != nil && c.copyable {
			if target.class == ClassObject && target.flags&objElemRecord == 0 {
				// Room for the names and the record's key.
				target.reserveProps(int(target.valn) + len(c.atoms) + 1)
			}
			if !spreadShaped[struct{}](r, target, o, c) {
				for i, k := range c.atoms {
					if err := r.defineOwnProp(target, k, o.vals()[c.slots[i]], propDefault); err != nil {
						return err
					}
				}
			}
			return r.copyRecord(target, o)
		}
	}
	if r.dictObject(o) && o.noIndexKeys() && r.dictCopyable(o) {
		// A dictionary object's table, in order: with no index keys and no
		// symbols, its order is the keys' order, and with no accessors
		// nothing a getter could see is read.
		if target.class == ClassObject && int(o.valn) > 1 {
			target.reserveProps(int(target.valn) + int(o.valn))
		}
		for i, k := range o.keys() {
			if k.flags&propDeleted != 0 || k.flags&propEnumerable == 0 {
				continue
			}
			if err := r.defineOwnProp(target, k.key, o.vals()[i], propDefault); err != nil {
				return err
			}
		}
		return nil
	}
	keys, err := r.ownKeysOf(o, true)
	if err != nil {
		return err
	}
	if target.class == ClassObject && len(keys) > 1 {
		// The table grows once rather than at every doubling.
		target.reserveProps(int(target.valn) + len(keys))
	}
	for _, k := range keys {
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
		if out := restByLayout[struct{}](r, src.Object(), excluded); out != nil {
			return Obj(out), nil
		}
		if out, ok := r.restShaped(src.Object(), excluded); ok {
			return Obj(out), nil
		}
	}
	out := newObject(r.proto.object, ClassObject)
	if src.IsNullish() {
		return Obj(out), nil
	}
	o, err := r.toObject(src)
	if err != nil {
		return Undefined, err
	}

	skip := make(map[Atom]bool, len(excluded))
	for _, e := range excluded {
		k, err := r.toPropertyKey(e)
		if err != nil {
			return Undefined, err
		}
		skip[k] = true
	}

	keys, err := r.ownKeysOf(o, true)
	if err != nil {
		return Undefined, err
	}
	for _, k := range keys {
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
func (r *Runtime) restShaped(o *Object, excluded []Value) (*Object, bool) {
	c := r.shapeKeys(o)
	rec := o.hasRecord()
	if rec {
		// Its names so, and its record's indices copied, less those
		// excluded.
		c = r.recordNames(o)
	}
	if c == nil || !c.copyable || len(excluded) > 8 {
		return nil, false
	}
	var skip [8]Atom
	for i, k := range excluded {
		if !k.IsString() {
			return nil, false
		}
		skip[i] = r.stringKey(k.String())
	}
	if !rec && o.flags&objHasExt == 0 {
		if out := restByAtoms[struct{}](r, o, excluded, skip[:len(excluded)]); out != nil {
			return out, true
		}
	}
	out := newLiteralObject(r.proto.object, ClassObject, max(len(c.atoms)-len(excluded), 1))
	for i, k := range c.atoms {
		if slices.Contains(skip[:len(excluded)], k) {
			continue
		}
		// A key of its own, none before it the same.
		out.appendProp(Property{key: k, flags: propDefault, value: o.vals()[c.slots[i]]})
	}
	if rec {
		if err := r.copyRecord(out, o); err != nil {
			return nil, false
		}
		for _, k := range skip[:len(excluded)] {
			if k.IsIndex() {
				out.recordDelete(k.Index())
			}
		}
	} else {
		keepRest[struct{}](r, o, out, c, excluded, skip[:len(excluded)])
	}
	return out, true
}

// argumentsData holds what a mapped arguments object aliases.
//
// mapped[i] is the parameter the index i was passed to, or nil where there is
// none: an argument beyond the declared parameters, one whose parameter is
// shadowed by a later one of the same name, or an index the program has since
// deleted or redefined.
type argumentsData struct {
	mapped []*upvalue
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
func (r *Runtime) newArgumentsObject(f *frame) *Object {
	o := r.newPrivateArguments(f)
	f.letArgumentsOut(o)
	return o
}

// argumentsOut is where the cell is open that marks a frame whose mapped
// arguments object others than the frame's own reads may have
// (letArgumentsOut). Nothing writes it.
var argumentsOut Value

// letArgumentsOut marks f, whose arguments object o is given away, where o
// is mapped: f's parameters may be read and written through it from here
// on, by whoever has it, so that native code, which holds them as values,
// may not go on with the frame (jitArgumentsAliased). The mark is a cell,
// the first of the frame's open ones: it lives as long as they do and goes
// with them where a generator's frame is moved; the end of a scope, which
// closes the cells open on the scope's registers and keeps the others in
// their order, leaves it; closed with them, it is no mark. A function that
// makes the object as a value of its own has no native code, and its frame
// needs none.
func (f *frame) letArgumentsOut(o *Object) {
	if jitBuilt && o.flags&objMappedArguments != 0 && !f.cl.fn.LetsArgumentsOut() && !f.argumentsAreOut() {
		ups := append(f.openUpvalues, &upvalue{slot: &argumentsOut})
		ups[0], ups[len(ups)-1] = ups[len(ups)-1], ups[0]
		f.openUpvalues = ups
	}
}

// argumentsAreOut reports whether f is marked (letArgumentsOut).
func (f *frame) argumentsAreOut() bool {
	return len(f.openUpvalues) != 0 && f.openUpvalues[0].slot == &argumentsOut
}

// readArguments is arguments[key] of f, whose arguments object o no one
// else has (newPrivateArguments) until a read is answered by more than the
// object's own plain element or nothing at all: a getter up its chain, or
// whatever else answers there, may be given it, so f is marked before the
// read. What converts the key runs before, with no way to the object. An
// index that aliases a parameter is the parameter's cell.
func (r *Runtime) readArguments(f *frame, o *Object, key Value) (Value, error) {
	if o.flags&objMappedArguments == 0 {
		return r.getIndexed(Obj(o), key)
	}
	if i := uint32(key.num); key.IsNumber() && float64(i) == key.num {
		if u := o.argumentBinding(i); u != nil {
			return u.get(), nil
		}
		if es := o.elemsOf(); uint(i) < uint(len(es)) && !isHole(es[i]) {
			return es[i], nil
		}
	}
	n, err := r.toPropertyName(key)
	if err != nil {
		return Undefined, err
	}
	k, ok := r.keyFor(o, n)
	if !ok {
		return Undefined, nil
	}
	if r.jitCounting() && !argumentsLack(o, k) {
		f.letArgumentsOut(o)
	}
	return r.getProp(o, k, Obj(o))
}

// argumentsLack reports whether neither o, an arguments object, nor
// anything up its chain has k, all of the chain ordinary objects, which
// nothing answers for.
func argumentsLack(o *Object, k Atom) bool {
	for p := o; p != nil; p = p.proto() {
		if p != o && p.class != ClassObject || p.findOwn(k) >= 0 {
			return false
		}
		if k.IsIndex() {
			if _, ok := p.getElem(k.Index()); ok {
				return false
			}
		}
	}
	return true
}

// newPrivateArguments is newArgumentsObject of an object f alone has, one
// its reads of arguments[k] are made from (rsArgsIndex), until a getter
// (readArguments) or an apply (regApplyArgs) is given it.
func (r *Runtime) newPrivateArguments(f *frame) *Object {
	// Its length, callee and Symbol.iterator are carried in the object's own
	// allocation, rather than in a table grown as each is added, and so are
	// its first few elements.
	mapped := f.cl != nil && f.cl.fn.MappedArguments
	kind := 0
	if mapped {
		kind = 1
	}
	if s := r.argsLayouts[kind]; s != nil && s.proto == r.proto.object && (!mapped || f.callee != nil) {
		// Only the shape is shared. In particular the realm must not
		// keep the first mapped callee or its captured bindings.
		callee := r.throwTypeErrorPair
		if mapped {
			callee = Obj(f.callee)
		}
		ao := newArgumentsStorage(s, len(f.args))
		ao.side.elems = append(ao.side.elems, f.args...)
		ao.setProperties(len(f.args), callee, r.arrayValuesFn)
		if mapped {
			r.mapArguments(&ao.Object, f)
		}
		return &ao.Object
	}
	ao := newArgumentsStorage(rootFor(ClassArguments, r.proto.object), len(f.args))
	ao.side.elems = append(ao.side.elems, f.args...)
	o := &ao.Object
	o.setOwnRaw(atomLength, Int(len(f.args)), propWritable|propConfigurable)
	if mapped {
		r.mapArguments(o, f)
	}
	switch {
	case !mapped:
		// An unmapped arguments object refuses to say what called it: the
		// property is there, and reading or writing it throws.
		r.defineAccessor(o, atomCallee, r.throwTypeErrorFn, r.throwTypeErrorFn, 0)
	case f.callee != nil:
		o.setOwnRaw(atomCallee, Obj(f.callee), propWritable|propConfigurable)
	}
	// An arguments object is iterable, using the same iterator as an array --
	// not merely an equivalent one but the very function Array.prototype.values
	// is, which a script can check.
	o.setOwnRaw(r.atoms.internSymbol(r.wellKnown.iterator),
		Obj(r.arrayValuesFn), propWritable|propConfigurable)
	r.argsLayouts[kind] = markProgram(layoutShapeOf(o))
	return o
}

// argumentsObject is an arguments object with room for its three
// properties and its first few elements in its own allocation. Each room
// fills one of Go's size classes on a 64-bit platform.
type argumentsObject[A [2]Value | [4]Value | [7]Value] struct {
	argumentsObject0
	room A
}

// argumentsObject0 is an arguments object with room for its three
// properties but none for its elements.
type argumentsObject0 struct {
	Object
	side   objectExt
	inline [3]Value
}

// setProperties fills the three slots in the order of the shared shape.
func (ao *argumentsObject0) setProperties(length int, callee Value, iterator *Object) {
	ao.inline = [3]Value{Int(length), callee, Obj(iterator)}
	ao.valn = uint32(len(ao.inline))
}

func newArgumentsObject0(s *shape) *argumentsObject0 {
	ao := &argumentsObject0{Object: Object{shape: s, class: ClassArguments, flags: objExtensible | objInlineProps}}
	ao.setRoom(&ao.inline[0], len(ao.inline))
	ao.embedExt(&ao.side)
	return ao
}

func newArgumentsObjectOf[A [2]Value | [4]Value | [7]Value](s *shape) *argumentsObject0 {
	ao := &argumentsObject[A]{}
	ao.Object = Object{shape: s, class: ClassArguments, flags: objExtensible | objInlineProps}
	ao.setRoom(&ao.inline[0], len(ao.inline))
	ao.embedExt(&ao.side)
	ao.side.elems = unsafe.Slice(&ao.room[0], len(ao.room))[:0]
	return &ao.argumentsObject0
}

// newArgumentsStorage returns an arguments object about to be given its
// three properties and n elements: one allocation, for up to seven.
func newArgumentsStorage(s *shape, n int) *argumentsObject0 {
	switch {
	case n == 0:
		return newArgumentsObject0(s)
	case n <= 2:
		return newArgumentsObjectOf[[2]Value](s)
	case n <= 4:
		return newArgumentsObjectOf[[4]Value](s)
	case n <= 7:
		return newArgumentsObjectOf[[7]Value](s)
	}
	return newArgumentsObject0(s)
}

// layoutShapeOf is the shared shape of a freshly made arguments object
// or match result. A loose shape shares a copy of its keys until changed.
func layoutShapeOf(o *Object) *shape {
	s := o.shape
	if int(o.valn) != 3 || s.n != 3 || s.unique && !s.loose || s.index != nil {
		return nil
	}
	if s.loose {
		s = &shape{proto: s.proto, loose: true, n: 3, keys: slices.Clone(s.keys[:3])}
	}
	return s
}

// mapArguments aliases each index to the parameter it was passed to.
//
// Two parameters may share a name in a sloppy simple list, and only the last of
// them is the one the name resolves to -- so only that one is mapped, and the
// earlier index is left alone.
func (r *Runtime) mapArguments(o *Object, f *frame) {
	fn := f.cl.fn
	n := fn.ParamCount
	if n > len(f.args) {
		n = len(f.args)
	}
	if n <= 0 {
		return
	}
	// The aliases are one allocation with the slice that holds them, but for
	// a parameter some closure has already captured.
	mapped := make([]*upvalue, n)
	var room []upvalue
	for i := n - 1; i >= 0; i-- {
		if !mapsArgument(fn, i) {
			continue
		}
		u := openUpvalue(f, i)
		if u == nil {
			if len(room) == 0 {
				room = make([]upvalue, i+1)
			}
			u = &room[i]
			u.slot = &f.locals[i]
			f.openUpvalues = append(f.openUpvalues, u)
		}
		mapped[i] = u
	}
	o.setData(&argumentsData{mapped: mapped})
	o.flags |= objMappedArguments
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
	if !isCallable(method) {
		return Undefined, r.throwTypeError("Symbol.asyncIterator is not a function")
	}
	iter, err := r.call(method, v, nil)
	if err != nil {
		return Undefined, err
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
	st := cursorOf(cursor)
	if st == nil {
		return Undefined, r.throwTypeError("not an iterator")
	}
	if st.forIn {
		return Undefined, r.throwTypeError("cannot delegate to a property enumeration")
	}
	if st.arr != nil {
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
		r.rejectPromise(p, thrownValue(err))
		return Obj(p)
	}
	return out
}

// asyncIterNext calls an async iterator's next method, returning the promise it
// produces. A synchronous iterator is wrapped so that both protocols can be
// driven by the same instruction sequence.
func (r *Runtime) asyncIterNext(cursor Value) (Value, error) {
	st := cursorOf(cursor)
	if st == nil {
		return Undefined, r.throwTypeError("not an iterator")
	}
	if st.forIn {
		return Undefined, r.throwTypeError("cannot iterate properties asynchronously")
	}
	if st.arr != nil {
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
	isDone := done.Truthy()

	out := r.newPromise()
	onFulfilled := r.newNativeFunc("", 1, func(rt *Runtime, _ Value, a []Value) (Value, error) {
		rt.resolvePromise(out, Obj(rt.iterResult(arg(a, 0), isDone)))
		return Undefined, nil
	})
	onRejected := r.newNativeFunc("", 1, func(rt *Runtime, _ Value, a []Value) (Value, error) {
		// A synchronous iterator that produced a rejected promise is done
		// with: the loop will never ask it for another value, so it is closed
		// here rather than left for the unwinding to reach. That is what makes
		// a generator's finally run before the rejection is delivered. The
		// cursor is marked done so that the unwinding does not close it again.
		if !isDone {
			st.done = true
			rt.closeIterator(st.iter)
		}
		rt.rejectPromise(out, arg(a, 0))
		return Undefined, nil
	})
	wrapped, err := r.toPromiseErr(value)
	if err != nil {
		// The value could not even be wrapped -- reading its constructor
		// threw -- so the result is rejected here rather than through a
		// promise of its own: there is nothing left to wait for.
		if !isDone {
			st.done = true
			r.closeIterator(st.iter)
		}
		r.rejectPromise(out, thrownValue(err))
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
	out := newObject(r.proto.array, ClassArray)
	for {
		v, ok, err := r.iterNext(cursor)
		if err != nil {
			return Undefined, err
		}
		if !ok {
			return Obj(out), nil
		}
		out.extOf().elems = append(out.elemsOf(), v)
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
func (r *Runtime) iterCloseNormal(cursor Value) error {
	st := cursorOf(cursor)
	if st == nil || st.forIn || st.done || st.arr != nil && !r.unwalkToClose(st) {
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
	if !isCallable(ret) {
		return r.throwTypeError("the iterator's return method is not callable")
	}
	obj, err := r.iterReturn(ret, st.iter)
	if err != nil {
		return err
	}
	if !obj {
		return r.throwTypeError("the iterator's return method must return an object")
	}
	return nil
}

// iterReturn calls ret, iter's return method, as a close calls it, and
// reports whether it handed back an object. %GeneratorPrototype%.return of
// this realm, on a generator, is applied directly, in its frame, without
// the result object it would make, which a close does not read: it is an
// object.
func (r *Runtime) iterReturn(ret, iter Value) (bool, error) {
	if n := r.genReturnFn; n != nil && ret.ref == unsafe.Pointer(n) && iter.IsObject() {
		if it := iter.Object(); it.class == ClassGenerator {
			if g := genOf(it); g != nil {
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
// its return method, or a delegation's throw or return.
func (r *Runtime) unwalk(st *iterState) {
	iter := newObject(r.proto.arrayIter, ClassIterator)
	iter.setData(&arrayIterData{a: arrayLike{o: st.arr}, kind: iterValues, i: int64(st.idx)})
	st.iter, st.next, st.arr = Obj(iter), Obj(r.arrayIterNextFn), nil
}

// unwalkToClose reports whether closing st, an array walked in place left
// before its end, runs anything, and if so unwalks it for the protocol to
// close: the iterator's return method is looked up, as IteratorClose looks
// it up, and %ArrayIteratorPrototype% or what it inherits from may have
// one a script gave it, which is called -- with the iterator, where the
// walk had got to -- as V8 calls one.
func (r *Runtime) unwalkToClose(st *iterState) bool {
	if r.arrayIterNoReturn() {
		return false
	}
	r.unwalk(st)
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
	for o := r.proto.arrayIter; o != nil; o = o.proto() {
		if !shapeClass(o.class) || o.synthesizes(atomReturn) || o.findOwn(atomReturn) >= 0 {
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
	st := cursorOf(cursor)
	if st == nil {
		return Undefined, false, r.throwTypeError("not an iterator")
	}
	st.delegation = true
	switch mode {
	case resumeThrow:
		if st.arr != nil {
			// The array's iterator, whose throw and return methods are
			// looked up as any delegate's: none of the intrinsics gives it
			// either, but a script may have.
			r.unwalk(st)
		}
		method, err := r.getValueProp(st.iter, r.atoms.intern("throw"))
		if err != nil {
			return Undefined, false, err
		}
		if !method.IsNullish() && !isCallable(method) {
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
		if st.arr != nil {
			r.unwalk(st)
		}
		method, err := r.getValueProp(st.iter, atomReturn)
		if err != nil {
			return Undefined, false, err
		}
		if method.IsNullish() {
			return sent, true, nil
		}
		if !isCallable(method) {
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
		if done.Truthy() {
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
func (r *Runtime) dictCopyable(o *Object) bool {
	for _, k := range o.keys() {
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
