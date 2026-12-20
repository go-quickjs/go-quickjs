package vm

import (
	"cmp"
	"math"
	"math/bits"
	"slices"
	"strconv"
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
// has it. While its indices are all below recordWordLimit the record is
// the slot's own word, a bit for each index, and their values packed
// (ordelems_word.go). Past that it is an ordElems: dense, its values by
// index with holes, while each index added is no more than maxRecordGap
// past the last, and past that a dictionary, made dense again where its
// indices would fill a dense record at least as well as a dictionary holds
// them. An index key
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
// record's own allocation, and a record of one word's made apart from its
// object (newRecordFor). A record grows its values by half again and 16.
const recordFirstRoom = 16

// elemsRecordSlot is the payload of the value an object keeps its record
// in, under atomElemsSlot (holdRecord), where the record is an ordElems: its
// pointer, in a value of no kind a script can hold, as weakMapRefsSlot's.
// It follows it.
const elemsRecordSlot = 5

// ordElemsFirst is a record with the room of its first dense values, in one
// allocation (newRecordRoom).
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
	n   int32
	top uint32
	// ver changes whenever an index is added or deleted, so that keys
	// made of the record's indices hold while it is the same
	// (recordForIn).
	ver uint32
	// room is how many dense values the record's own allocation has room
	// for, right after it (newRecordRoom).
	room int32
}

// recordable reports whether o keeps its plain index keys in a record: an
// ordinary object made without side fields, whose own elements, if any,
// would be there.
func recordable(o *Object) bool {
	return o.class == ClassObject && o.flags&objHasExt == 0
}

// hasIndexed reports whether o has elements or a record of its index keys:
// one test of its flags where it has neither, as most objects have.
func (o *Object) hasIndexed() bool {
	return o.flags&(objHasExt|objElemRecord) != 0 && (o.flags&objElemRecord != 0 || len(o.extAt().elems) != 0)
}

// hasRecord reports whether o keeps its index keys in a record.
func (o *Object) hasRecord() bool { return o.flags&objElemRecord != 0 }

// recordSlotOf is the place of o's record, nil where it has none.
func (o *Object) recordSlotOf() *Value {
	if o.flags&objElemRecord == 0 {
		return nil
	}
	return o.recordSlot()
}

// newRecordFor gives o, recordable and with none, an empty record for a
// first index i, and the place it is in: of one word where i is below
// recordWordLimit, in the room o's allocation has for it (newRecordBlock)
// or, where it has none, with the room of a first store's
// (recordFirstRoom); a dense ordElems otherwise.
func (o *Object) newRecordFor(i uint32) *Value {
	if i < recordWordLimit {
		o.newWordRecord(cmp.Or(int(o.recBlock), recordFirstRoom))
	} else {
		o.holdRecord(newRecordRoom(recordFirstRoom))
	}
	return &o.vals()[o.valn-1]
}

// holdRecord gives o, recordable and with none, the record e, in its private
// property atomElemsSlot.
func (o *Object) holdRecord(e *ordElems) {
	v := Value{num: mkTag(KindUninitialized, elemsRecordSlot), ref: unsafe.Pointer(e)}
	o.appendProp(Property{key: atomElemsSlot, flags: propPrivate, value: v})
	o.flags |= objElemRecord
}

// recordRoomFor is the room newRecordRoom makes a record of n dense values,
// no more than recordFirstRoom, with in its own allocation.
func recordRoomFor(n int) int {
	switch {
	case n <= 4:
		return 4
	case n <= 8:
		return 8
	case n <= 12:
		return 12
	}
	return recordFirstRoom
}

// newRecordRoom is an empty record with room for n dense values, in its own
// allocation where n is no more than recordFirstRoom (ordElems.room).
func newRecordRoom(n int) *ordElems {
	var e *ordElems
	switch {
	case n <= 4:
		f := &struct {
			ordElems
			room [4]Value
		}{}
		e = &f.ordElems
		e.dense = f.room[:0]
	case n <= 8:
		f := &struct {
			ordElems
			room [8]Value
		}{}
		e = &f.ordElems
		e.dense = f.room[:0]
	case n <= 12:
		f := &struct {
			ordElems
			room [12]Value
		}{}
		e = &f.ordElems
		e.dense = f.room[:0]
	case n <= recordFirstRoom:
		f := &ordElemsFirst{}
		e = &f.ordElems
		e.dense = f.room[:0]
	default:
		e = &ordElems{dense: make([]Value, 0, n)}
	}
	if n <= recordFirstRoom {
		e.room = int32(cap(e.dense))
	}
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

// set gives index i the value v where the record has it, reporting whether
// it does: a write of an index the record has, which finds it once.
func (e *ordElems) set(i uint32, v Value) bool {
	if e.dict != nil {
		if _, ok := e.dict[i]; ok {
			e.dict[i] = v
			return true
		}
		return false
	}
	if uint(i) >= uint(len(e.dense)) || isHole(e.dense[i]) {
		return false
	}
	e.dense[i] = v
	return true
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
		e.top = max(e.top, i+1)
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
	d := make(map[uint32]Value, int(e.n)+1)
	for i, v := range e.dense {
		if !isHole(v) {
			d[uint32(i)] = v
		}
	}
	e.dict, e.dense, e.top = d, nil, uint32(len(e.dense))
}

// maybeDense makes a dictionary record dense again where its indices, i the
// last added, would fill a dense record at least as well as it holds them
// (recordDenseFactor).
func (e *ordElems) maybeDense(i uint32) {
	e.top = max(e.top, i+1)
	if uint64(e.top) > uint64(recordDenseFactor)*uint64(e.n) {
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
func (r *Runtime) recordKeyCount(o *Object) (int, bool) {
	n := o.recCount()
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
// lists them -- o's record's indices, ascending, then o's names in their
// order -- each made a key (keyString), and their atoms to atoms where it is
// not nil.
func (r *Runtime) recordKeys(o *Object, keys []Value, atoms []Atom) {
	var buf [64]uint32
	j := 0
	for _, i := range o.recIndices(buf[:0]) {
		a := indexAtomOf(i)
		keys[j] = Str(r.keyString(a))
		if atoms != nil {
			atoms[j] = a
		}
		j++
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

// recordForIn is the keys a for...in visits on o, an ordinary object with a
// record whose table has no index key (recordKeyCount) -- its record's
// indices, then o's names -- and the layout they are o's names of while o
// keeps it, nil for a loose one, which changes in place. They are made once
// for the record's indices as they are and o's layout, and kept, the last
// record's (Runtime.dictKeys), as a dictionary's are (dictForIn): Object.keys
// and a loop over one object again take them as they are. A record of one
// word is told by its indices, so that objects of one layout and the same
// indices share the keys; an ordElems by itself and its version.
func (r *Runtime) recordForIn(o *Object) (*forInKeys, *shape) {
	return r.recordForInAt(o, o.recordSlot())
}

// recordForInAt is recordForIn with the place of o's record, v, found
// already.
//
//go:noinline
func (r *Runtime) recordForInAt(o *Object, v *Value) (*forInKeys, *shape) {
	s := o.shape
	held := !s.unique || !s.loose
	word := recordWord(v)
	var e *ordElems
	var b uint64
	if word {
		b = wordBits(v)
	} else {
		e = (*ordElems)(v.ref)
	}
	if d := &r.dictKeys; held && d.shape == s && (!s.unique || s.seen()) &&
		(word && d.word && d.bits == b || !word && d.rec == e && d.ver == e.ver) {
		return d.keys, s
	}
	n, ok := r.recordKeyCount(o)
	if !ok {
		return nil, nil
	}
	c := &forInKeys{keys: make([]Value, n), atoms: make([]Atom, n)}
	r.recordKeys(o, c.keys, c.atoms)
	if !held {
		return c, nil
	}
	if word {
		// Where the record is in the table, while the layout's places
		// stay where they are (not a loose one's), and its count of
		// indices: what the JIT's forInStart gives a cursor over an
		// object of the layout whose record is still b.
		at := -1
		if !s.loose {
			at = int(uintptr(unsafe.Pointer(v)) - uintptr(unsafe.Pointer(o.valp)))
		}
		r.dictKeys = dictKeys{shape: remember(s), keys: c, word: true, bits: b, at: at, n: bits.OnesCount64(b)}
	} else {
		r.dictKeys = dictKeys{shape: remember(s), keys: c, rec: e, ver: e.ver}
	}
	return c, s
}

// noRecordNames is what a layout keeps for recordNames where its table has
// an index key, which goes among the record's: none to take.
var noRecordNames = &forInKeys{}

// recordNames is the enumerable own string keys of o's table -- o an
// ordinary object with a record of its index keys, of a layout objects
// share -- with each one's place and whether every enumerable property of
// the table is data under a string key (copyable), as shapeKeys has a plain
// object's: made once for the layout and kept with it (shapeSide.recNames).
// With the record's indices before them they are o's keys, as ownKeys lists
// them. It is nil for a layout of o's own or a loose one, and where the
// table has an index key -- given attributes, or past 2^31 -- which goes
// among the record's.
func (r *Runtime) recordNames(o *Object) *forInKeys {
	s := o.shape
	if o.class != ClassObject || s == nil || s.unique || s.loose {
		return nil
	}
	if sd := s.side; sd == nil || sd.recNames == nil {
		keepRecordNames[struct{}](s, r.makeRecordNames(o))
	}
	if c := s.side.recNames; c != noRecordNames {
		return c
	}
	return nil
}

// makeRecordNames makes recordNames's keys of o's layout.
//
//go:noinline
func (r *Runtime) makeRecordNames(o *Object) *forInKeys {
	c := &forInKeys{copyable: true}
	for i, p := range o.keys() {
		if p.flags&propDeleted != 0 {
			continue
		}
		if p.key.IsIndex() {
			return noRecordNames
		}
		if p.flags&propPrivate != 0 {
			continue
		}
		if r.atoms.IsSymbol(p.key) {
			if p.flags&propEnumerable != 0 {
				c.copyable = false
			}
			continue
		}
		if _, ok := r.atoms.arrayIndex(p.key); ok {
			return noRecordNames
		}
		if p.flags&propEnumerable == 0 {
			continue
		}
		if p.flags&propAccessor != 0 {
			c.copyable = false
		}
		c.keys = append(c.keys, Str(r.keyString(p.key)))
		c.atoms = append(c.atoms, p.key)
		c.slots = append(c.slots, int32(i))
	}
	return c
}

// keepRecordNames keeps c, recordNames's keys of layout s, on s's side.
//
//go:noinline
func keepRecordNames[_ any](s *shape, c *forInKeys) {
	sideOf[struct{}](s).recNames = c
}

// copyFrom makes e, a record with no index, a copy of f.
func (e *ordElems) copyFrom(f *ordElems) {
	if f.dict != nil {
		e.dict = make(map[uint32]Value, len(f.dict))
		for k, v := range f.dict {
			e.dict[k] = v
		}
		e.dense = nil
	} else if len(f.dense) <= cap(e.dense) {
		e.dense = append(e.dense[:0], f.dense...)
	} else {
		e.dense = slices.Clone(f.dense)
	}
	e.n, e.top = f.n, f.top
	e.ver++
}

// copyRecord defines on t, as CopyDataProperties does, the indices of so's
// record, each a plain data property: the record copied whole where t, an
// ordinary extensible object, has no index key yet -- a spread's object --
// a record of one word to one of as much room as it has indices, else each
// index defined in turn.
func (r *Runtime) copyRecord(t *Object, so *Object) error {
	v := so.recordSlot()
	var n int
	if b := math.Float64bits(v.num); b>>63 == 0 {
		n = bits.OnesCount64(b)
	} else {
		n = int((*ordElems)(v.ref).n)
	}
	if n == 0 {
		return nil
	}
	if recordable(t) && t.flags&(objExtensible|objElemRecord|objElemsWatched) == objExtensible && !tableHasIndex(t) {
		if recordWord(v) {
			b := wordBits(v)
			src := wordValues(v, so.recRoom)[:n]
			t.newWordRecord(n)
			tv := &t.vals()[t.valn-1]
			copy(wordValues(tv, t.recRoom), src)
			tv.num = math.Float64frombits(b)
			return nil
		}
		e := (*ordElems)(v.ref)
		d := newRecordRoom(len(e.dense))
		d.copyFrom(e)
		t.holdRecord(d)
		return nil
	}
	var buf [64]uint32
	for _, i := range so.recIndices(buf[:0]) {
		if v, ok := so.recGet(i); ok {
			if err := r.defineOwnProp(t, indexAtomOf(i), v, propDefault); err != nil {
				return err
			}
		}
	}
	return nil
}

// tableHasIndex reports whether o's table has an index key an atom carries,
// which noIndexKeys answers at once where its index has never had one.
func tableHasIndex(o *Object) bool {
	if o.noIndexKeys() {
		return false
	}
	for _, p := range o.keys() {
		if p.key.IsIndex() && p.flags&propDeleted == 0 {
			return true
		}
	}
	return false
}

// assignRecord is Object.assign's [[Set]] on t of the indices of so's
// record e, ascending, each as so has it when it comes to it: one a setter
// of t's has taken out of the record, or deleted, is asked the long way.
func (r *Runtime) assignRecord(t, so *Object) error {
	var buf [64]uint32
	for _, i := range so.recIndices(buf[:0]) {
		k := indexAtomOf(i)
		v, ok := Undefined, false
		if so.hasRecord() {
			v, ok = so.recGet(i)
		}
		if !ok {
			en, err := r.isEnumerable(so, k)
			if err != nil {
				return err
			}
			if !en {
				continue
			}
			if v, err = r.getProp(so, k, Obj(so)); err != nil {
				return err
			}
		}
		if _, err := r.setProp(t, k, v, Obj(t), true); err != nil {
			return err
		}
	}
	return nil
}

// recordValues is Object.values(o), or Object.entries(o) where entries, of
// o with a record of its index keys whose table's enumerable properties
// are all data (recordNames): the record's indices', then the names', read
// where they are, as nothing a getter could see runs. It is nil for the
// long way.
//
//go:noinline
func (r *Runtime) recordValues(o *Object, entries bool) *Object {
	if !o.hasRecord() {
		return nil
	}
	c := r.recordNames(o)
	if c == nil || !c.copyable {
		return nil
	}
	a := newArrayObject(r.proto.array, o.recCount()+len(c.atoms))
	out := a.elemsOf()
	j := 0
	var buf [64]uint32
	for _, i := range o.recIndices(buf[:0]) {
		v, _ := o.recGet(i)
		if entries {
			v = Obj(r.newArrayFrom([]Value{Str(r.keyString(indexAtomOf(i))), v}))
		}
		out[j] = v
		j++
	}
	vals := o.vals()
	for i := range c.atoms {
		v := vals[c.slots[i]]
		if entries {
			v = Obj(r.newArrayFrom([]Value{c.keys[i], v}))
		}
		out[j] = v
		j++
	}
	return a
}

// reviveRecordKeys is the keys a reviver's walk visits on o, an object with
// a record of its index keys, or nil for the long way (recordForIn).
func (r *Runtime) reviveRecordKeys(o *Object) *forInKeys {
	if o.hasRecord() {
		c, _ := r.recordForIn(o)
		return c
	}
	return nil
}

// writeRecord is writeLayout's start of o, with a record of its index
// keys, l its layout's jsonLayout: each index of the record, ascending,
// with its value as o has it when it comes to it -- one a toJSON took out
// of the record, or deleted, read the long way, as Get reads it -- and
// whether it wrote any.
func (e *jsonEncoder) writeRecord(buf []byte, v Value, o *Object, inner []byte, l *jsonLayout) ([]byte, bool, error) {
	// The keys are the record's indices as the walk starts, and each value
	// is read as its key is written. An ordElems is held, as it stays the
	// object's. A record of one word's values are read in place, the j-th
	// key's at j, while the walk has run nothing that could change the
	// object: no replacer, no toJSON, which a value needsApply for.
	slot := o.recordSlot()
	if b := math.Float64bits(slot.num); b>>63 == 0 && inner == nil {
		return e.writeWordRecord(buf, v, o, b, slot.ref, l)
	}
	written := false
	var ibuf [64]uint32
	idx := ibuf[:0]
	var rec *ordElems
	var vals unsafe.Pointer
	if b := math.Float64bits(slot.num); b>>63 == 0 {
		for vals = slot.ref; b != 0; b &= b - 1 {
			idx = append(idx, uint32(bits.TrailingZeros64(b)))
		}
	} else {
		rec = (*ordElems)(slot.ref)
		idx = rec.indices(idx)
	}
	for j, i := range idx {
		if err := e.rt.tick(); err != nil {
			return buf, written, err
		}
		if len(buf) >= e.limit {
			if err := e.charged(len(buf)); err != nil {
				return buf, written, err
			}
		}
		k := indexAtomOf(i)
		val, ok := Undefined, false
		switch {
		case vals != nil:
			val, ok = *(*Value)(unsafe.Add(vals, uintptr(j)*unsafe.Sizeof(Value{}))), true
		case rec != nil:
			val, ok = rec.get(i)
		case o.hasRecord():
			val, ok = o.recGet(i)
		}
		var err error
		if !ok {
			if val, err = e.rt.getProp(o, k, v); err != nil {
				return buf, written, err
			}
		}
		if e.needsApply(val) {
			vals = nil
			if val, err = e.apply(v, k, val); err != nil {
				return buf, written, err
			}
		}
		// As in writeLayout, a value with no JSON form takes its key back.
		mark := len(buf)
		if written {
			buf = append(buf, ',')
			buf = append(buf, inner...)
		}
		buf = appendIndexKey(buf, i)
		if inner != nil {
			buf = append(buf, ' ')
		}
		if buf, ok, err = e.encode(buf, val); err != nil {
			return buf, written, err
		}
		if !ok {
			buf = buf[:mark]
			continue
		}
		written = true
	}
	return buf, written, nil
}

// appendIndexKey appends index i's key quoted, and a colon.
func appendIndexKey(buf []byte, i uint32) []byte {
	if i < 10 {
		return append(buf, '"', byte('0'+i), '"', ':')
	}
	buf = append(buf, '"')
	buf = strconv.AppendUint(buf, uint64(i), 10)
	return append(buf, '"', ':')
}

// writeWordRecord is writeRecord of a record of one word of the indices b,
// its values at vals, written with no indent: its keys' text is the
// layout's, made for the last indices it wrote (jsonLayout's recBits), and
// made again for others. Each value is read in place, by its rank, while
// the walk has run nothing that could change the object, and past that as
// writeRecord reads it.
func (e *jsonEncoder) writeWordRecord(buf []byte, v Value, o *Object, b uint64, vals unsafe.Pointer, l *jsonLayout) ([]byte, bool, error) {
	if l.recBits != b || l.recText == "" {
		var t []byte
		ends := l.recEnds[:0]
		for x := b; x != 0; x &= x - 1 {
			t = append(t, ',')
			t = appendIndexKey(t, uint32(bits.TrailingZeros64(x)))
			ends = append(ends, uint32(len(t)))
		}
		l.recBits, l.recText, l.recEnds = b, string(t), ends
	}
	text, ends := l.recText, l.recEnds
	written := false
	from := 0
	j := 0
	for x := b; x != 0; x &= x - 1 {
		end := int(ends[j])
		key := text[from:end]
		from = end
		if err := e.rt.tick(); err != nil {
			return buf, written, err
		}
		if len(buf) >= e.limit {
			if err := e.charged(len(buf)); err != nil {
				return buf, written, err
			}
		}
		var val Value
		var err error
		ok := false
		if vals != nil {
			val, ok = *(*Value)(unsafe.Add(vals, uintptr(j)*unsafe.Sizeof(Value{}))), true
		} else if o.hasRecord() {
			val, ok = o.recGet(uint32(bits.TrailingZeros64(x)))
		}
		j++
		if !ok {
			if val, err = e.rt.getProp(o, indexAtomOf(uint32(bits.TrailingZeros64(x))), v); err != nil {
				return buf, written, err
			}
		}
		if e.needsApply(val) {
			vals = nil
			if val, err = e.apply(v, indexAtomOf(uint32(bits.TrailingZeros64(x))), val); err != nil {
				return buf, written, err
			}
		}
		// As in writeLayout, a value with no JSON form takes its key back.
		mark := len(buf)
		if written {
			buf = append(buf, key...)
		} else {
			buf = append(buf, key[1:]...)
		}
		if buf, ok, err = e.encode(buf, val); err != nil {
			return buf, written, err
		}
		if !ok {
			buf = buf[:mark]
			continue
		}
		written = true
	}
	return buf, written, nil
}

// jsonIndexed is an index key of an object JSON.parse is making, and its
// value (jsonParser.indices).
type jsonIndexed struct {
	index uint32
	// Never compared: no equality function made for it (layouteq.txt).
	_ [0]func()
	v Value
}

// jsonIndexKey is the index key names, where it is an index short enough for
// an atom to carry, which an ordinary object keeps in its record.
func jsonIndexKey(key string) (uint32, bool) {
	if len(key) == 0 || key[0] > '9' {
		return 0, false
	}
	i, ok := arrayIndexOf(key)
	return i, ok && i < atomIndexTag
}

// parseObjectStopped is the rest of an object whose next key, key, the walk
// cannot take (nextShape) and which begins with a digit: parseObjectFrom's
// where it is an index. Any other has the object made, with what it has so
// far and room for the keys to come, and the rest put in its table.
//
//go:noinline
func (p *jsonParser) parseObjectStopped(cur *shape, mark int, ctx uint32, key string) (Value, error) {
	if _, isIndex := jsonIndexKey(key); isIndex {
		return p.parseObjectFrom(cur, mark, ctx, key)
	}
	return p.parseEntries(p.objectOf(cur, mark, jsonRoomLeft), nil, key)
}

// parseObjectFrom parses what is left of an object from key, the colon
// after it still to come, which may be an index. cur is the layout of the
// object's keys so far, whose values are on scratch from mark, and ctx its
// place in the document.
//
// An index key is the object's record's (ordElems): its value is kept
// apart, on p.indices above those of the objects around this one, and the
// walk goes on from where it stood. It is a loop of its own so that
// parseObject's asks nothing about indices for an object without one; one
// here whose key only began as an index does is made as parseObject makes
// it.
//
//go:noinline
func (p *jsonParser) parseObjectFrom(cur *shape, mark int, ctx uint32, key string) (Value, error) {
	imark, n := len(p.indices), uint32(len(p.scratch)-mark)
	for {
		index, isIndex := jsonIndexKey(key)
		if !isIndex {
			c := p.nextShape(cur, key)
			if c == nil {
				o := p.objectOf(cur, mark, jsonRoomLeft)
				p.putIndices(o, imark)
				return p.parseEntries(o, nil, key)
			}
			cur = c
		}
		p.skipSpace()
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return Undefined, p.rt.throwSyntaxError("expected ':' in JSON at position %d", p.pos)
		}
		p.pos++
		p.skipSpace()
		if !isIndex {
			n++
			p.ctx = (ctx + n) * 0x9E3779B1
		}
		v, err := p.parseValueAt()
		if err != nil {
			return Undefined, err
		}
		if isIndex {
			if p.indices == nil {
				// The document's first index key: the scratch of the
				// parses before, if they had any, empty.
				p.indices, p.st.indices = p.st.indices, nil
			}
			p.indices = append(p.indices, jsonIndexed{index: index, v: v})
		} else {
			p.scratch = append(p.scratch, v)
		}
		p.skipSpace()
		if p.pos >= len(p.src) {
			return Undefined, p.rt.throwSyntaxError("unexpected end of JSON input")
		}
		switch p.src[p.pos] {
		case ',':
			p.pos++
		case '}':
			p.pos++
			if slot := &p.hints[ctx>>(32-jsonHintBits)]; cur != *slot {
				*slot = cur
			} else {
				cur.marks |= shapeTaken
			}
			if len(p.indices) == imark {
				return Obj(p.objectPair(cur, mark)), nil
			}
			return Obj(p.objectWithIndices(cur, mark, imark)), nil
		default:
			return Undefined, p.rt.throwSyntaxError(
				"expected ',' or '}' in JSON at position %d", p.pos)
		}
		p.skipSpace()
		if p.pos >= len(p.src) || p.src[p.pos] != '"' {
			return Undefined, p.rt.throwSyntaxError(
				"expected a property name in JSON at position %d", p.pos)
		}
		if key, err = p.parseString(); err != nil {
			return Undefined, err
		}
	}
}

// putIndices gives o, an object JSON.parse has just made, the index keys
// parsed for it, from mark up, in its record, and takes them off: a record
// of one word with room for them all where each is below recordWordLimit,
// else one made dense at once, in one allocation, where they fill it at
// least as well as a dictionary would hold them.
func (p *jsonParser) putIndices(o *Object, mark int) {
	ix := p.indices[mark:]
	if len(ix) == 0 {
		return
	}
	top := uint32(0)
	for _, x := range ix {
		top = max(top, x.index)
	}
	if top < recordWordLimit {
		var b uint64
		for _, x := range ix {
			b |= 1 << x.index
		}
		p.fillWordRecord(o, b, mark)
		return
	}
	room := recordFirstRoom
	if need := int(top) + 1; need <= recordDenseFactor*len(ix) {
		room = need
	}
	o.holdRecord(newRecordRoom(room))
	v := &o.vals()[o.valn-1]
	for _, x := range ix {
		o.recPutAt(v, x.index, x.v)
	}
	clear(ix)
	p.indices = p.indices[:mark]
}

// fillWordRecord gives o a record of one word of the indices b, those
// parsed for it from mark up, and takes them off: their values in index
// order, placed by rank at once, the last of an index given twice its
// value. The record's values go in the room o's allocation has for them,
// where it has enough (newWordRecord).
func (p *jsonParser) fillWordRecord(o *Object, b uint64, mark int) {
	ix := p.indices[mark:]
	o.newWordRecord(bits.OnesCount64(b))
	v := &o.vals()[o.valn-1]
	vals := wordValues(v, o.recRoom)
	for _, x := range ix {
		vals[wordRank(b, x.index)] = x.v
	}
	v.num = math.Float64frombits(b)
	clear(ix)
	p.indices = p.indices[:mark]
}

// recordGet is the value of o's index i in its record, if it has one with
// the index.
func (o *Object) recordGet(i uint32) (Value, bool) {
	if o.flags&objElemRecord != 0 {
		return o.recGet(i)
	}
	return Undefined, false
}

// recordAdd gives o, recordable, its plain index i of value v in its record,
// made where slot, the place of o's record found already, is nil: a store
// finds the record once. The index is in no table of o's. A watched
// prototype's protector is broken first (elemsBroken), as an element added
// to it breaks it.
func (o *Object) recordAdd(slot *Value, i uint32, v Value) {
	if verifyShapes && slot != o.recordSlotOf() {
		panic("vm: a record's place found before a change of its object's table")
	}
	if slot == nil {
		slot = o.newRecordFor(i)
	}
	if o.flags&objElemsWatched != 0 && !o.recHas(i) {
		elemsBroken[struct{}](o)
	}
	o.recPutAt(slot, i, v)
}

// recordDelete deletes o's index i from its record, reporting whether it
// was there: a plain index is configurable.
func (o *Object) recordDelete(i uint32) bool {
	if o.flags&objElemRecord != 0 {
		return o.recRemove(i)
	}
	return false
}

// recordTake removes o's index i from its record, where it is, so that the
// table may have it -- given other attributes or an accessor -- and gives
// its value.
func (o *Object) recordTake(i uint32) (Value, bool) {
	if o.flags&objElemRecord == 0 {
		return Undefined, false
	}
	v, ok := o.recGet(i)
	if ok {
		o.recRemove(i)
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
		slot := o.recordSlotOf()
		if slot != nil && o.recSetAt(slot, i, v) {
			return true
		}
		if o.findOwn(indexAtomOf(i)) >= 0 {
			return false
		}
		o.recordAdd(slot, i, v)
		return true
	}
	o.recordTake(i)
	return false
}

// tableMayHaveIndex reports whether o's table may have an index key: an
// index given other attributes or an accessor, or one too large for an atom
// to carry, is in the table, not in its record. A shared layout's keys are
// read once and the answer kept on it (shapeKeysRead); a layout of o's own,
// or a loose one, whose keys change in place, or none, may have one. A
// store of an index the record lacks asks it before it looks for the key in
// the table (findOwn), which an object filled in as a table of indices,
// whose table has none, had done at each.
func tableMayHaveIndex(o *Object) bool {
	// Small enough to inline: a layout read and found to have none says
	// so in one test, as only a shared one is marked read, for good.
	if s := o.shape; s != nil && s.marks&(shapeKeysRead|shapeIndexKey) == shapeKeysRead {
		return false
	}
	return tableMayHaveIndexRead(o)
}

// tableMayHaveIndexRead is tableMayHaveIndex where the layout has not been
// read, or has an index, or is not shared.
//
//go:noinline
func tableMayHaveIndexRead(o *Object) bool {
	s := o.shape
	if s == nil || s.unique || s.loose {
		return true
	}
	if s.marks&shapeKeysRead == 0 {
		s.marks |= shapeKeysRead
		for _, k := range s.keys[:s.n] {
			if k.key.IsIndex() {
				s.marks |= shapeIndexKey
				break
			}
		}
	}
	return s.marks&shapeIndexKey != 0
}

// indexAtomOf is the atom of index i, one an atom carries.
func indexAtomOf(i uint32) Atom { return Atom(atomIndexTag | i) }

// setRecordOrdinary is the write of key, an index, to o, an ordinary object
// it is assigned on, recordable, by setProp and setOrdinaryIndex: one its
// record has is written, and one nothing has -- not o's table, nor any
// object up its chain, all ordinary objects or arrays with no index
// (noneIndexed) -- is added to its record, if it may be extended. It
// reports whether it wrote it; the long way does whatever else. The record
// is found once, and the index looked for in it once: a store had found the
// record three times (elemRecord, then the addition's), and the index twice
// (has, then put).
//
//go:noinline
func setRecordOrdinary(o *Object, key Atom, v Value) bool {
	i := key.Index()
	slot := o.recordSlotOf()
	if slot != nil {
		// An index the record has is written in place: a record of one
		// word's at its rank.
		if b := math.Float64bits(slot.num); b>>63 == 0 {
			if i < recordWordLimit && b&(1<<i) != 0 {
				*wordAt(slot, wordRank(b, i)) = v
				return true
			}
		} else if (*ordElems)(slot.ref).set(i, v) {
			return true
		}
	}
	if o.flags&objExtensible == 0 || tableMayHaveIndex(o) && o.findOwn(key) >= 0 || !noneIndexed(o.proto()) {
		return false
	}
	o.recordAdd(slot, i, v)
	return true
}

// indexData reads an index small enough for an atom along an ordinary
// prototype chain. The receiver's dense elements have already missed.
// A record can answer without a shape transition, and a shared shape
// with no index keys lets the walk skip the table. Stop before anything
// that needs the full read, in particular a getter or a proxy, so that
// it sees the original receiver.
func (r *Runtime) indexData(o *Object, i uint32) (Value, bool) {
	for depth := 0; o != nil; o, depth = o.proto(), depth+1 {
		if depth > maxChainDepth || o == r.global || o.class != ClassObject && o.class != ClassArray {
			return Undefined, false
		}
		if o.flags&objElemRecord != 0 {
			if v, ok := o.recGet(i); ok {
				return v, true
			}
		} else if depth != 0 && o.flags&objHasExt != 0 {
			if e := o.elemsOf(); uint(i) < uint(len(e)) && !isHole(e[i]) {
				return e[i], true
			}
		}
		if o.valn == 0 || !tableMayHaveIndex(o) {
			continue
		}
		if j := o.findOwn(indexAtomOf(i)); j >= 0 {
			if o.shape.keys[j].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
				return Undefined, false
			}
			return o.valAt(int(j)), true
		}
	}
	return Undefined, true
}
