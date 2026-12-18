package vm

import (
	"math"
	"math/bits"
	"unsafe"
)

// A record of one word.
//
// A record whose indices are all below recordWordLimit is no ordElems but
// its slot itself: the slot's number word says which indices it has, a bit
// each, and its ref points at their values, packed in index order with no
// hole between them, so that index i's value is the one after as many as
// the word has below i (wordRank). The values' room is the object's
// recRoom. A tagged value has the number word's sign bit set (tagBase), a
// record of one word never: which form a record is, is that bit
// (recordWord). The word is a number to whatever asks a value's kind of it
// -- the memory meter, a walk of a table's values -- so that its ref, which
// only the collector follows, is passed by; its key is private, which no
// script, copy or JSON path reads.
//
// So a record of the indices a script gives an object as a table of up to
// 62 numbers is the values it holds and one word, where a dense record of
// them had a header of 48 bytes and a value for each index up to the
// highest, holes and all: an object given 16 indices a third dense had
// grown its record from 16 values to 40 to 76, three allocations and 2.2
// KB, against one of 256 bytes. An index of recordWordLimit or more makes
// the record an ordElems, dense or a dictionary, for good.

// recordWordLimit is the first index a record of one word cannot hold: its
// bits are a number word's, whose sign bit stays clear.
const recordWordLimit = 63

// recordWordRoom is the most values a record of one word has room for.
const recordWordRoom = recordWordLimit

// recordWord reports whether v, the value an object keeps its record in, is
// a record of one word.
func recordWord(v *Value) bool {
	return math.Float64bits(v.num)>>63 == 0
}

// wordBits is the indices of v, a record of one word, a bit each.
func wordBits(v *Value) uint64 { return math.Float64bits(v.num) }

// wordRank is the place among the values of a record of indices bits of
// index i, below recordWordLimit: how many of its indices are below i.
func wordRank(bits64 uint64, i uint32) int {
	return bits.OnesCount64(bits64 & (1<<i - 1))
}

// wordValues is the values of v, a record of one word, in room for room.
func wordValues(v *Value, room uint8) []Value {
	if v.ref == nil {
		return nil
	}
	return unsafe.Slice((*Value)(v.ref), int(room))
}

// wordAt is the place of the j-th value of v, a record of one word with
// more than j values or room for them.
func wordAt(v *Value, j int) *Value {
	return (*Value)(unsafe.Add(v.ref, uintptr(j)*unsafe.Sizeof(Value{})))
}

// wordValue is a record of one word of indices bits64 whose values start at
// vals.
func wordValue(bits64 uint64, vals *Value) Value {
	return Value{num: math.Float64frombits(bits64), ref: unsafe.Pointer(vals)}
}

// recordSlot is the place in o's table of the value its record is in, o
// having one: at the place its layout keeps the record's key
// (shape.recSlot), found once for the layout.
func (o *Object) recordSlot() *Value {
	if s := o.shape; s != nil && s.recSlot > 0 {
		return &o.vals()[s.recSlot-1]
	}
	return o.findRecordSlot()
}

// findRecordSlot is recordSlot where the place is not known yet: it finds
// the record's key, and notes its place on the object's layout: a shared
// one's keys stay where they are, and so do the keys of one of its own,
// whose deletes leave tombstones (tombstone) and which only a function's
// table inserts into (insertProp); not a loose one's, which change in place.
//
//go:noinline
func (o *Object) findRecordSlot() *Value {
	i := o.findOwn(atomElemsSlot)
	if i < 0 {
		panic("vm: an object marked with a record of its elements has none")
	}
	if s := o.shape; s != nil && !s.loose && i < math.MaxInt16 {
		s.recSlot = int16(i + 1)
	}
	return &o.vals()[i]
}

// recGet is the value of o's index i in its record, o having one, and
// whether the record has it: where its layout knows the record's place, a
// record of one word's bit and the value at its rank, or an ordElems's
// lookup, the record found once.
func (o *Object) recGet(i uint32) (Value, bool) {
	s := o.shape
	if s == nil || s.recSlot == 0 {
		return o.recGetSlow(i)
	}
	v := &o.vals()[s.recSlot-1]
	b := math.Float64bits(v.num)
	if b>>63 != 0 {
		return (*ordElems)(v.ref).get(i)
	}
	if i >= recordWordLimit || b&(1<<i) == 0 {
		return Undefined, false
	}
	return *wordAt(v, wordRank(b, i)), true
}

// recGetSlow is recGet where o's layout does not know its record's place
// yet.
//
//go:noinline
func (o *Object) recGetSlow(i uint32) (Value, bool) {
	v := o.recordSlot()
	if !recordWord(v) {
		return (*ordElems)(v.ref).get(i)
	}
	b := wordBits(v)
	if i >= recordWordLimit || b&(1<<i) == 0 {
		return Undefined, false
	}
	return wordValues(v, o.recRoom)[wordRank(b, i)], true
}

// recHas reports whether o's record, o having one, has index i.
func (o *Object) recHas(i uint32) bool {
	v := o.recordSlot()
	if b := math.Float64bits(v.num); b>>63 == 0 {
		return i < recordWordLimit && b&(1<<i) != 0
	}
	return (*ordElems)(v.ref).has(i)
}

// recSet gives index i of o's record, o having one, the value v where the
// record has it, reporting whether it does.
func (o *Object) recSet(i uint32, val Value) bool { return o.recSetAt(o.recordSlot(), i, val) }

// recSetAt is recSet with the place of o's record, found already.
func (o *Object) recSetAt(v *Value, i uint32, val Value) bool {
	if b := math.Float64bits(v.num); b>>63 == 0 {
		if i >= recordWordLimit || b&(1<<i) == 0 {
			return false
		}
		*wordAt(v, wordRank(b, i)) = val
		return true
	}
	return (*ordElems)(v.ref).set(i, val)
}

// recCount is how many indices o's record, o having one, has.
func (o *Object) recCount() int {
	v := o.recordSlot()
	if !recordWord(v) {
		return int((*ordElems)(v.ref).n)
	}
	return bits.OnesCount64(wordBits(v))
}

// recIndices appends the indices of o's record, o having one, to dst,
// ascending.
func (o *Object) recIndices(dst []uint32) []uint32 {
	v := o.recordSlot()
	if !recordWord(v) {
		return (*ordElems)(v.ref).indices(dst)
	}
	for b := wordBits(v); b != 0; b &= b - 1 {
		dst = append(dst, uint32(bits.TrailingZeros64(b)))
	}
	return dst
}

// recPut gives o's record, o having one, index i of value val, adding it
// where the record has none: an index of recordWordLimit or more makes a
// record of one word an ordElems.
func (o *Object) recPut(i uint32, val Value) { o.recPutAt(o.recordSlot(), i, val) }

// recPutAt is recPut with the place of o's record, found already. An index
// above the record's highest, as indices given ascending come, is placed
// after the last value; one below moves the values above it up by one,
// each by a store of its own, at most 62.
func (o *Object) recPutAt(v *Value, i uint32, val Value) {
	b := math.Float64bits(v.num)
	if b>>63 != 0 {
		(*ordElems)(v.ref).put(i, val)
		return
	}
	if i >= recordWordLimit {
		o.recordToElems(v).put(i, val)
		return
	}
	n := bits.OnesCount64(b)
	if b>>i == 0 && n < int(o.recRoom) {
		*wordAt(v, n) = val
		v.num = math.Float64frombits(b | 1<<i)
		return
	}
	j := wordRank(b, i)
	if b&(1<<i) != 0 {
		*wordAt(v, j) = val
		return
	}
	if n == int(o.recRoom) {
		// By half again and 16 (recordFirstRoom), as a dense record
		// grows, up to the most a word holds.
		vals := wordValues(v, o.recRoom)
		room := min(max(n+1, n+n/2+recordFirstRoom), recordWordRoom)
		grown := make([]Value, room)
		copy(grown, vals[:j])
		copy(grown[j+1:], vals[j:n])
		grown[j] = val
		// The values left are cleared: in the object's own allocation
		// (recBlock), the room a record made later takes.
		clear(vals)
		o.recRoom = uint8(room)
		*v = wordValue(b|1<<i, &grown[0])
		return
	}
	for k := n; k > j; k-- {
		*wordAt(v, k) = *wordAt(v, k-1)
	}
	*wordAt(v, j) = val
	v.num = math.Float64frombits(b | 1<<i)
}

// recRemove deletes index i from o's record, o having one, reporting
// whether it had it.
func (o *Object) recRemove(i uint32) bool {
	v := o.recordSlot()
	if !recordWord(v) {
		return (*ordElems)(v.ref).remove(i)
	}
	b := wordBits(v)
	if i >= recordWordLimit || b&(1<<i) == 0 {
		return false
	}
	j, n := wordRank(b, i), bits.OnesCount64(b)
	v.num = math.Float64frombits(b &^ (1 << i))
	if j < n-1-j && o.recRoom > 1 {
		// Fewer values below than above: those below move up by one, and
		// the values start one later, in one less room -- none moves
		// where the lowest index goes, as a queue's do. The room keeps one
		// value at least, so that ref stays within its allocation.
		for k := j; k > 0; k-- {
			*wordAt(v, k) = *wordAt(v, k-1)
		}
		*wordAt(v, 0) = Value{}
		v.ref = unsafe.Pointer(wordAt(v, 1))
		o.recRoom--
		return true
	}
	for k := j; k < n-1; k++ {
		*wordAt(v, k) = *wordAt(v, k+1)
	}
	*wordAt(v, n-1) = Value{}
	return true
}

// recordToElems makes o's record of one word, at v, an ordElems of the same
// indices, and gives it.
//
//go:noinline
func (o *Object) recordToElems(v *Value) *ordElems {
	b := wordBits(v)
	vals := wordValues(v, o.recRoom)
	top := 0
	if b != 0 {
		top = 64 - bits.LeadingZeros64(b)
	}
	e := newRecordRoom(max(top, recordFirstRoom))
	for j, b2 := 0, b; b2 != 0; j, b2 = j+1, b2&(b2-1) {
		e.put(uint32(bits.TrailingZeros64(b2)), vals[j])
	}
	*v = Value{num: mkTag(KindUninitialized, elemsRecordSlot), ref: unsafe.Pointer(e)}
	clear(vals)
	o.recRoom = 0
	return e
}

// newWordRecord gives o, recordable and with none, an empty record of one
// word with room for room values, no more than recordWordRoom: the room its
// own allocation has for them (newRecordBlock), where that is as much, and
// otherwise room of its own.
func (o *Object) newWordRecord(room int) {
	var v Value
	if b := int(o.recBlock); b != 0 && b >= room {
		v, room = wordValue(0, (*Value)(o.recordBlockAt())), b
	} else if room > 0 {
		vals := make([]Value, room)
		v = wordValue(0, &vals[0])
	}
	o.recRoom = uint8(room)
	o.appendProp(Property{key: atomElemsSlot, flags: propPrivate, value: v})
	o.flags |= objElemRecord
}

// recordWordIf is the word of o's record where o has one of one word.
func (o *Object) recordWordIf() (uint64, bool) {
	if o.flags&objElemRecord == 0 {
		return 0, false
	}
	if v := o.recordSlot(); recordWord(v) {
		return wordBits(v), true
	}
	return 0, false
}

// recWordOf is the record of one word of o, o having a record, with its
// values, or false where o's record is an ordElems.
func (o *Object) recWordOf() (b uint64, vals []Value, ok bool) {
	v := o.recordSlot()
	if !recordWord(v) {
		return 0, nil, false
	}
	return wordBits(v), wordValues(v, o.recRoom), true
}
