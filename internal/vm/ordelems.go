package vm

import (
	"slices"
	"unsafe"
)

// An ordinary object's index keys.
//
// An array keeps its elements apart from its table. Kept in an ordinary
// object's table like names, its index keys would be in its layout: a table
// of character codes, a map of numbers, an object that is an array's like,
// each would have a layout for each of its keys, and objects given the same
// indices in another order, or other indices, other layouts still. Of the
// 49,400 shapes Web Tooling's bundle held after loading so, 21,000 were of
// index keys.
//
// So an ordinary object (ClassObject, made without side fields) keeps its
// index keys that are plain -- data, writable, enumerable and configurable,
// as an assignment or a literal makes them -- in a record of its own
// (ordElems), under a private key of its table, atomElemsSlot, as one
// whose prototype is in its table keeps that (polyproto.go). Its layout
// gains that one key, whatever its indices are, and objElemRecord says it
// has it. The record is dense, its values by index with holes,
// while each index added is no more than maxRecordGap past the last, and
// past that a dictionary, made dense again where its indices would fill a
// dense record at least as well as a dictionary holds them. An index key
// given other attributes or an accessor is in the table, as an array's are
// (objHasSparseElements), and so is an index too large for an atom to
// carry, 2^31 or more, whose key is a string.
//
// An index is in the record or in the table, never both. Whatever reads an
// own property asks the record where the key is an index, as it asks an
// array's elements (getElem), and whatever lists, copies or counts the
// keys of an object with a record takes the long way: its layout does not
// say them.

// maxRecordGap is the most indices a dense record leaves as holes past its
// last to take one.
const maxRecordGap = 1024

// recordDenseFactor bounds how much larger than a dictionary record's
// entries its indices may reach for it to be made dense again: an entry of
// three words, in a dictionary twice as large as what it holds.
const recordDenseFactor = 6

// recordFirstRoom is the room a record's dense values are made with, in the
// record's own allocation. A record grows its dense values by half again
// and 16.
const recordFirstRoom = 16

// elemsRecordSlot is the payload of the value an object keeps its record
// in, under atomElemsSlot (newElemRecord): the record's pointer, in a value
// of no kind a script can hold, as weakMapRefsSlot's. It follows it.
const elemsRecordSlot = 5

// ordElemsFirst is a record with the room of its first dense values, in one
// allocation (newElemRecord).
type ordElemsFirst struct {
	ordElems
	room [recordFirstRoom]Value
}

// ordElems is an ordinary object's record of its plain index keys.
type ordElems struct {
	// dense is the values by index, holes where there is none, while dict
	// is nil.
	dense []Value
	// dict is the values by index once the record is a dictionary.
	dict map[uint32]Value
	// n is how many indices the record has, and top, of a dictionary, one
	// past the largest it has had since it was made one.
	n   int
	top uint64
	// ver changes whenever an index is added or deleted, so that keys
	// made of the record's indices hold while it is the same
	// (recordForIn).
	ver uint32
}

// recordable reports whether o keeps its plain index keys in a record: an
// ordinary object made without side fields, whose own elements, if any,
// would be there.
func recordable(o *Object) bool {
	return o.class == ClassObject && o.flags&objHasExt == 0
}

// elemRecord is o's record of its index keys, nil where it has none.
func (o *Object) elemRecord() *ordElems {
	if o.flags&objElemRecord == 0 {
		return nil
	}
	return o.heldElemRecord()
}

// heldElemRecord is elemRecord of an object that has one: at the place its
// layout keeps the record's key (shape.recSlot), found once for the
// layout.
func (o *Object) heldElemRecord() *ordElems {
	if s := o.shape; s != nil && s.recSlot > 0 {
		return (*ordElems)(o.valAt(int(s.recSlot - 1)).ref)
	}
	return o.findElemRecord()
}

// findElemRecord is heldElemRecord where the place is not known yet: it
// finds the record's key, and notes its place on the object's layout: a
// shared one's keys stay where they are, and so do the keys of one of its
// own, whose deletes leave tombstones (tombstone) and which only a
// function's table inserts into (insertProp); not a loose one's, which
// change in place.
//
//go:noinline
func (o *Object) findElemRecord() *ordElems {
	i := o.findOwn(atomElemsSlot)
	if i < 0 {
		panic("vm: an object marked with a record of its elements has none")
	}
	if s := o.shape; s != nil && !s.loose {
		s.recSlot = i + 1
	}
	return (*ordElems)(o.valAt(int(i)).ref)
}

// newElemRecord gives o, recordable and with none, an empty record, in its
// private property atomElemsSlot.
//
//go:noinline
func (o *Object) newElemRecord() *ordElems {
	f := &ordElemsFirst{}
	e := &f.ordElems
	e.dense = f.room[:0]
	v := Value{num: mkTag(KindUninitialized, elemsRecordSlot), ref: unsafe.Pointer(e)}
	o.appendProp(Property{key: atomElemsSlot, flags: propPrivate, value: v})
	o.flags |= objElemRecord
	return e
}

// get is the value of index i, and whether the record has it.
func (e *ordElems) get(i uint32) (Value, bool) {
	if e.dict != nil {
		v, ok := e.dict[i]
		return v, ok
	}
	if uint(i) >= uint(len(e.dense)) || isHole(e.dense[i]) {
		return Undefined, false
	}
	return e.dense[i], true
}

// has reports whether the record has index i.
func (e *ordElems) has(i uint32) bool {
	_, ok := e.get(i)
	return ok
}

// put gives index i the value v, adding it where the record has none.
func (e *ordElems) put(i uint32, v Value) {
	if e.dict != nil {
		if _, ok := e.dict[i]; !ok {
			e.n++
			e.ver++
			e.dict[i] = v
			e.maybeDense(i)
			return
		}
		e.dict[i] = v
		return
	}
	if uint(i) < uint(len(e.dense)) {
		if isHole(e.dense[i]) {
			e.n++
			e.ver++
		}
		e.dense[i] = v
		return
	}
	if uint(i)-uint(len(e.dense)) > maxRecordGap {
		e.toDict()
		e.dict[i] = v
		e.n++
		e.ver++
		e.top = max(e.top, uint64(i)+1)
		return
	}
	if uint(i) >= uint(cap(e.dense)) {
		// By half again and 16 (recordFirstRoom).
		d := make([]Value, len(e.dense), max(int(i)+1, cap(e.dense)+cap(e.dense)/2+16))
		copy(d, e.dense)
		e.dense = d
	}
	for uint(len(e.dense)) < uint(i) {
		e.dense = append(e.dense, elemHole)
	}
	e.dense = append(e.dense, v)
	e.n++
	e.ver++
}

// toDict makes the record a dictionary of the indices it has.
func (e *ordElems) toDict() {
	d := make(map[uint32]Value, e.n+1)
	for i, v := range e.dense {
		if !isHole(v) {
			d[uint32(i)] = v
		}
	}
	e.dict, e.dense, e.top = d, nil, uint64(len(e.dense))
}

// maybeDense makes a dictionary record dense again where its indices, i the
// last added, would fill a dense record at least as well as it holds them
// (recordDenseFactor).
func (e *ordElems) maybeDense(i uint32) {
	e.top = max(e.top, uint64(i)+1)
	if e.top > uint64(recordDenseFactor*e.n) {
		return
	}
	top := uint64(0)
	for k := range e.dict {
		top = max(top, uint64(k)+1)
	}
	dense := make([]Value, top)
	for k := range dense {
		dense[k] = elemHole
	}
	for k, v := range e.dict {
		dense[k] = v
	}
	e.dense, e.dict = dense, nil
}

// remove deletes index i, reporting whether the record had it.
func (e *ordElems) remove(i uint32) bool {
	if e.dict != nil {
		if _, ok := e.dict[i]; !ok {
			return false
		}
		delete(e.dict, i)
		e.n--
		e.ver++
		return true
	}
	if uint(i) >= uint(len(e.dense)) || isHole(e.dense[i]) {
		return false
	}
	e.dense[i] = elemHole
	e.n--
	e.ver++
	// The last index gone, the dense record is no longer than what it has.
	for len(e.dense) != 0 && isHole(e.dense[len(e.dense)-1]) {
		e.dense = e.dense[:len(e.dense)-1]
	}
	return true
}

// indices appends the record's indices to dst, ascending.
func (e *ordElems) indices(dst []uint32) []uint32 {
	if e.dict != nil {
		from := len(dst)
		for k := range e.dict {
			dst = append(dst, k)
		}
		slices.Sort(dst[from:])
		return dst
	}
	for i, v := range e.dense {
		if !isHole(v) {
			dst = append(dst, uint32(i))
		}
	}
	return dst
}

// recordKeyCount is how many enumerable own string keys o has, an ordinary
// object with record e: e's indices and the enumerable names of its table.
// It is false where the table has an index key too, given attributes or
// past 2^31, which goes among e's, for the long way to sort.
func (r *Runtime) recordKeyCount(o *Object, e *ordElems) (int, bool) {
	n := e.n
	for _, p := range o.keys() {
		if p.flags&propDeleted != 0 {
			continue
		}
		if p.key.IsIndex() {
			return 0, false
		}
		if p.flags&(propEnumerable|propPrivate) != propEnumerable || r.atoms.IsSymbol(p.key) {
			continue
		}
		if _, ok := r.atoms.arrayIndex(p.key); ok {
			return 0, false
		}
		n++
	}
	return n, true
}

// recordKeys writes to keys the keys recordKeyCount counted, as ownKeys
// lists them -- e's indices, ascending, then o's names in their order --
// each made a key (keyString), and their atoms to atoms where it is not
// nil.
func (r *Runtime) recordKeys(o *Object, e *ordElems, keys []Value, atoms []Atom) {
	j := 0
	if e.dict == nil {
		for i, v := range e.dense {
			if !isHole(v) {
				a := indexAtomOf(uint32(i))
				keys[j] = Str(r.keyString(a))
				if atoms != nil {
					atoms[j] = a
				}
				j++
			}
		}
	} else {
		for _, i := range e.indices(make([]uint32, 0, e.n)) {
			a := indexAtomOf(i)
			keys[j] = Str(r.keyString(a))
			if atoms != nil {
				atoms[j] = a
			}
			j++
		}
	}
	for _, p := range o.keys() {
		if p.flags&(propEnumerable|propPrivate|propDeleted) != propEnumerable || r.atoms.IsSymbol(p.key) {
			continue
		}
		keys[j] = Str(r.keyString(p.key))
		if atoms != nil {
			atoms[j] = p.key
		}
		j++
	}
}

// recordForIn is the keys a for...in visits on o, an ordinary object with
// record e whose table has no index key (recordKeyCount) -- e's indices,
// then o's names -- and the layout they are o's names of while o keeps it,
// nil for a loose one, which changes in place. They are made once for e
// as it is and o's layout, and kept, the last record's (Runtime.dictKeys,
// by e and its ver), as a dictionary's are (dictForIn): Object.keys and a
// loop over one object again take them as they are.
//
//go:noinline
func (r *Runtime) recordForIn(o *Object, e *ordElems) (*forInKeys, *shape) {
	s := o.shape
	held := !s.unique || !s.loose
	if d := &r.dictKeys; held && d.rec == e && d.ver == e.ver && d.shape == s && (!s.unique || s.seen) {
		return d.keys, s
	}
	n, ok := r.recordKeyCount(o, e)
	if !ok {
		return nil, nil
	}
	c := &forInKeys{keys: make([]Value, n), atoms: make([]Atom, n)}
	r.recordKeys(o, e, c.keys, c.atoms)
	if !held {
		return c, nil
	}
	r.dictKeys = dictKeys{shape: remember(s), keys: c, rec: e, ver: e.ver}
	return c, s
}

// recordGet is the value of o's index i in its record, if it has one with
// the index.
func (o *Object) recordGet(i uint32) (Value, bool) {
	if e := o.elemRecord(); e != nil {
		return e.get(i)
	}
	return Undefined, false
}

// recordPut gives o, recordable, its plain index i of value v in its
// record, made where it has none; the index is in no table of o's. A watched
// prototype's protector is broken first (elemsBroken), as an element added to
// it breaks it.
//
//go:noinline
func (o *Object) recordPut(i uint32, v Value) {
	e := o.elemRecord()
	if e == nil {
		e = o.newElemRecord()
	}
	if o.flags&objElemsWatched != 0 && !e.has(i) {
		elemsBroken[struct{}](o)
	}
	e.put(i, v)
}

// recordDelete deletes o's index i from its record, reporting whether it
// was there: a plain index is configurable.
func (o *Object) recordDelete(i uint32) bool {
	if e := o.elemRecord(); e != nil {
		return e.remove(i)
	}
	return false
}

// recordTake removes o's index i from its record, where it is, so that the
// table may have it -- given other attributes or an accessor -- and gives
// its value.
func (o *Object) recordTake(i uint32) (Value, bool) {
	e := o.elemRecord()
	if e == nil {
		return Undefined, false
	}
	v, ok := e.get(i)
	if ok {
		e.remove(i)
	}
	return v, ok
}

// plainIndex reports whether key is an index o keeps in its record where it
// has it plain: an index an atom carries, of a recordable object.
func plainIndex(o *Object, key Atom) bool {
	return key.IsIndex() && recordable(o)
}

// setOwnRecord is setOwnRaw for o, recordable, and its index i: a plain one
// not in its table goes to its record, reporting that it did; one of other
// attributes leaves the record, for the table to have it.
//
//go:noinline
func (o *Object) setOwnRecord(i uint32, v Value, flags propFlags) bool {
	if flags == propDefault {
		if o.flags&objElemRecord != 0 && o.elemRecord().has(i) {
			o.elemRecord().put(i, v)
			return true
		}
		if o.findOwn(indexAtomOf(i)) >= 0 {
			return false
		}
		o.recordPut(i, v)
		return true
	}
	o.recordTake(i)
	return false
}

// indexAtomOf is the atom of index i, one an atom carries.
func indexAtomOf(i uint32) Atom { return Atom(atomIndexTag | i) }

// setRecordOrdinary is the write of key, an index, to o, an ordinary object
// it is assigned on, recordable, by setProp and setOrdinaryIndex: one its
// record has is written, and one nothing has -- not o's table, nor any
// object up its chain, all ordinary objects or arrays with no index
// (noneIndexed) -- is added to its record, if it may be extended. It
// reports whether it wrote it; the long way does whatever else.
//
//go:noinline
func setRecordOrdinary(o *Object, key Atom, v Value) bool {
	i := key.Index()
	if e := o.elemRecord(); e != nil && e.has(i) {
		e.put(i, v)
		return true
	}
	if o.flags&objExtensible == 0 || o.findOwn(key) >= 0 || !noneIndexed(o.proto()) {
		return false
	}
	o.recordPut(i, v)
	return true
}

// recordRead is getIndexed's read of o's index n, a number, from its record,
// where it is an index the record has.
//
//go:noinline
func recordRead(o *Object, n float64) (Value, bool) {
	i := uint32(n)
	if float64(i) != n || i >= atomIndexTag {
		return Undefined, false
	}
	return o.recordGet(i)
}
