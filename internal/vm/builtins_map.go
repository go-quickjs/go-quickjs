package vm

// Map, Set, WeakMap and WeakSet.
//
// The weak collections have storage of their own, in weakmap.go and
// weakset.go: a WeakMap's values live on its keys and a WeakSet holds weak
// references only, and neither is iterated. This file has their methods, and
// Map's and Set's storage.
//
// Map and Set share one structure. Keys are compared by SameValueZero, which is
// strict equality except that NaN equals itself, and iteration follows
// insertion order -- both are observable, so the storage is a hash index over
// an entry list in insertion order rather than a plain Go map.
//
// Deletion tombstones an entry instead of removing it, because the
// specification requires that an entry deleted during iteration is skipped
// while the entries around it keep their positions. The tombstones are
// dropped once they are as many as the live entries, or when the index next
// grows; an iterator that was between entries then finds its place again by
// the order the entries were added in (see mapCursor).

import (
	"hash/maphash"
	"math/bits"
	"sort"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// mapEntry is one key/value pair. A Set stores the key in both fields, which is
// what its iteration protocol reports.
type mapEntry struct {
	key, value Value
	// seq numbers the entries in the order they were added, from 1. The list
	// stays in that order through every compaction, so an iterator that has
	// lost its place finds it again by the last entry it gave.
	seq uint64
}

// deletedKey is the key of a deleted entry. No script can hold it, so no key
// matches it, and nothing it referred to is kept alive.
var deletedKey = Value(tagDeletedKey)

// mapSlot is one place in a collection's index: the hash of an entry's key,
// and 1 + where the entry is, or 0 in a slot never used.
type mapSlot struct {
	hash uint32
	at   int32
}

// jsMap is the shared storage for Map and Set.
//
// Entries live in a card-marked KindValueArray on Runtime.heap as interleaved
// [key0, val0, key1, val1, ...] slots, written with the element barrier so
// inserting into a large old Map dirties only one card instead of rescanning
// the whole map (TestHeapLargeMapOneInsert). Sequence numbers and the hash
// index contain no heap references and stay out of GC tracing.
type jsMap struct {
	rt         *Runtime
	owner      Object
	entriesRef heap.Ref
	entriesLen int
	entriesCap int
	seqs       []uint64
	// index finds an entry by its key: open addressing with linear probing,
	// over a power-of-two table at most half full. Every entry has a slot,
	// a deleted one too, until the next rebuild drops it; so a lookup never
	// has to tell an emptied slot from a used one, and a delete leaves the
	// index alone.
	//
	// It is the collection's own rather than a Go map because a key's hash
	// and its equality are SameValueZero's: a Go map would need a key struct
	// boxing every kind of key, or one map for each kind.
	index []mapSlot
	size  int
	// seq is the last seq given to an entry.
	seq uint64
	// gen counts the compactions, each of which moves entries; a cursor that
	// last looked at another generation finds its place again.
	gen uint32
}

func newJSMap(rt *Runtime) *jsMap { return &jsMap{rt: rt} }

func (m *jsMap) entriesHdrSlots() (*heap.ValueArrayHeader, []Value) {
	hdr := (*heap.ValueArrayHeader)(m.rt.refs.Ptr(m.entriesRef))
	return hdr, unsafe.Slice((*Value)(unsafe.Add(unsafe.Pointer(hdr), heap.ValueArrayHdrSize)), 2*m.entriesCap)
}

func (m *jsMap) entryKey(j int) Value {
	return Value(*m.rt.refs.Slot(m.entriesRef, uint32(2*j)))
}

func (m *jsMap) entryVal(j int) Value {
	return Value(*m.rt.refs.Slot(m.entriesRef, uint32(2*j+1)))
}

func (m *jsMap) entryPair(j int) (Value, Value) {
	p := (*[2]Value)(unsafe.Pointer(m.rt.refs.Slot(m.entriesRef, uint32(2*j))))
	return p[0], p[1]
}

func (m *jsMap) entryDeleted(j int) bool {
	return m.entryKey(j).sameBits(deletedKey)
}

// mostEntries is how many entries the storage of a Map or a Set has room for. The index
// goes further: its positions to 2^31 - 1.
func (m *jsMap) mostEntries() int { return int(m.rt.heap.MaxElems() / 2) }

// growEntries allocates a fresh KindValueArray holding newCap key/value pairs
// (2*newCap slots), copying the existing entriesLen pairs and running the owner
// object barrier when attaching the new store.
func (m *jsMap) growEntries(newCap int) {
	if newCap <= 0 {
		m.entriesRef = heap.RefNull
		m.entriesCap = 0
		m.entriesLen = 0
		m.seqs = nil
		m.rt.payloadResized(m.owner, m)
		return
	}
	m.moveEntries(m.newEntries(newCap), newCap)
}

// newEntries is storage for n entries. It panics where the heap has no room for it, which
// ends the runtime: so a change to m that needs it has it before it begins.
func (m *jsMap) newEntries(n int) heap.Ref {
	ref, err := m.rt.heap.AllocValueArray(heap.KindValueArray, roomFor(n*2))
	if err != nil {
		panic(err)
	}
	return ref
}

// moveEntries is growEntries into ref, storage for newCap entries (newEntries).
func (m *jsMap) moveEntries(ref heap.Ref, newCap int) {
	if m.entriesLen > 0 && m.entriesRef != heap.RefNull {
		nSlots := 2 * m.entriesLen
		src := unsafe.Slice(m.rt.heap.ValueArraySlotPtr(m.entriesRef, 0), nSlots)
		dst := unsafe.Slice(m.rt.heap.ValueArraySlotPtr(ref, 0), nSlots)
		copy(dst, src) // store: into storage just made (newEntries), which is young
		m.rt.heap.ValueArrayHeader(ref).InitLen = uint32(nSlots)
	}
	m.entriesRef = ref
	m.entriesCap = newCap
	if cap(m.seqs) < newCap {
		ns := make([]uint64, m.entriesLen, newCap)
		copy(ns, m.seqs)
		m.seqs = ns
	} else if len(m.seqs) > m.entriesLen {
		m.seqs = m.seqs[:m.entriesLen]
	}
	if m.owner != 0 {
		m.rt.heap.ObjectBarrier(heap.Ref(m.owner))
		m.rt.payloadResized(m.owner, m)
	}
}

// mapSeed seeds the hash of every key, so that a script cannot pick keys that
// all land in one place of the index without knowing it. It is made once per
// process and never changes, so any number of runtimes may share it.
var mapSeed = maphash.MakeSeed()

// mapSalt is mapSeed for the keys hashed by their bits rather than by
// maphash.
var mapSalt = maphash.String(mapSeed, "jsMap")

// mixHash spreads a word over a hash: murmur3's finalizer, salted.
func mixHash(x uint64) uint32 {
	x ^= mapSalt
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	x *= 0xc4ceb9fe1a85ec53
	x ^= x >> 33
	return uint32(x)
}

// keyHash is the hash of a key of a Map or a Set, which canonicalKey has
// made the one form of its value: equal keys hash alike.
//
// A string is hashed by its text and a BigInt by its value, since two of
// either can be the same key and different values. Anything else is the same
// key exactly when its bits are the same: an object or a symbol by its
// reference, the engine's heap moving nothing.
func keyHash(rt *Runtime, k Value) uint32 {
	if k.isImmKey() {
		return mixHash(k.immBits())
	}
	if k.IsString() {
		return strKeyHash(rt.strFlatView(k.String()))
	}
	if k.isHeapBig() {
		// One held in its Value is hashed by its bits, below, which are its
		// value's alone.
		neg, words := rt.bigIntParts(k.heapBigInt())
		h := uint64(1)
		if neg {
			h = ^h
		}
		for _, w := range words {
			h = (h ^ uint64(w)) * 0x100000001b3
		}
		return mixHash(h)
	}
	return mixHash(k.refHashBits())
}

// strKeyHash is the hash of a string key's text, WTF-8, which spells a
// string one way. Up to 16 bytes -- most keys -- it is the hash Go's
// runtime gives them where it has no AES (memhashFallback, from wyhash):
// the bytes as two words that together hold them all, each keyed and
// multiplied 64 by 64 bits into 128 whose halves are combined, then again
// with the length, keyed by mapSeed (mapSalt); past that maphash's. maphash.String's
// call through the runtime's hash had cost a short key more than hashing
// it: a seventh of map_delete's time.
func strKeyHash(s string) uint32 {
	n := len(s)
	var a, b uint64
	switch {
	case n == 0:
	case n < 4:
		a = uint64(s[0]) | uint64(s[n>>1])<<8 | uint64(s[n-1])<<16
	case n <= 8:
		a, b = load32(s), load32(s[n-4:])
	case n <= 16:
		a, b = load64(s), load64(s[n-8:])
	default:
		return uint32(maphash.String(mapSeed, s))
	}
	// The keys are wyhash's, each salted with mapSalt, mapSeed's.
	h := mulMix(mapSalt^0x8bb84b93962eacc9^uint64(n), mulMix(a^mapSalt^0x4b33a62ed433d4a3, b^mapSalt^0xa0761d6478bd642f))
	return uint32(h ^ h>>32)
}

// mulMix is a times b, 64 by 64 bits into 128, its halves combined.
func mulMix(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	return hi ^ lo
}

// load32 and load64 are the first 4 or 8 bytes of s, little-endian.
func load32(s string) uint64 {
	_ = s[3]
	return uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24
}

func load64(s string) uint64 {
	_ = s[7]
	return uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
		uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56
}

// equalKeyContent compares keys with different representations that can
// still be equal by SameValueZero.
func equalKeyContent(rt *Runtime, a, k Value) bool {
	switch k.Kind() {
	case KindString:
		return a.IsString() && rt.strEquals(a.String(), k.String())
	case KindBigInt:
		// One held in its Value is the same key only as the same bits.
		return a.isHeapBig() && k.isHeapBig() && rt.bigIntCmp(a.heapBigInt(), k.heapBigInt()) == 0
	}
	return false
}

// canonicalKey is a key as a Map or Set keeps it: -0 as +0, which
// Map.prototype.set and Set.prototype.add both say, and every NaN as the one.
// The two zeros are the one key, and the one kept is what keys(), forEach and
// the rest hand back.
func canonicalKey(k Value) Value {
	if k.IsNumber() {
		return Float(k.Number() + 0) // -0 + 0 is +0
	}
	return k
}

// find returns the entry index on a hit. On a miss it returns -1 and the
// empty index slot, which an insertion can use until the table is rebuilt.
func (m *jsMap) find(k Value, h uint32) (int, uint32) {
	if len(m.index) == 0 {
		return -1, 0
	}
	mask := uint32(len(m.index) - 1)
	for i := h & mask; ; i = (i + 1) & mask {
		s := m.index[i]
		if s.at == 0 {
			return -1, i
		}
		if s.hash != h {
			continue
		}
		j := int(s.at - 1)
		stored := m.entryKey(j)
		if stored.sameBits(k) || equalKeyContent(m.rt, stored, k) {
			// A deleted entry's key matches nothing.
			return j, 0
		}
	}
}

// lookup is find for any key a script passes.
func (m *jsMap) lookup(k Value) int {
	k = canonicalKey(k)
	j, _ := m.find(k, keyHash(m.rt, k))
	return j
}

// place gives entry j a slot in the index, which has a free one.
func (m *jsMap) place(h uint32, j int) {
	m.index[m.freeSlot(h)] = mapSlot{hash: h, at: int32(j + 1)}
}

func (m *jsMap) freeSlot(h uint32) uint32 {
	mask := uint32(len(m.index) - 1)
	i := h & mask
	for m.index[i].at != 0 {
		i = (i + 1) & mask
	}
	return i
}

// add appends an entry for a key find did not find, with its hash. Where the storage has
// as many as fit, or Go has no memory for more, it adds none, and the script is stopped: it
// reports whether it added one. What there was is there still.
func (m *jsMap) add(k, v Value, h, slot uint32) bool {
	if 2*(m.entriesLen+1) > len(m.index) {
		if !m.rebuild() {
			return m.noRoom()
		}
		slot = m.freeSlot(h)
	}
	if m.entriesLen >= m.entriesCap {
		most := m.mostEntries()
		if m.entriesLen >= most {
			if m.size >= most {
				m.rt.stopAtMost("Map or Set", most, "entries")
				return false
			}
			if !m.rebuild() { // without the deleted ones
				return m.noRoom()
			}
			slot = m.freeSlot(h)
		}
		if m.entriesLen >= m.entriesCap {
			more := min(max(2*m.entriesCap, 4), most)
			if uint64(more)*8 >= m.rt.heap.AsksFrom() && !m.roomForSeqs(more) {
				return m.noRoom()
			}
			m.growEntries(more)
		}
		if m.entriesLen >= m.entriesCap {
			panic("vm: an entry past a collection's storage")
		}
	}
	j := m.entriesLen
	m.entriesLen++
	m.fillEntry(j, k, v, h, slot)
	return true
}

// fillEntry gives the new last entry its sequence number and index slot.
func (m *jsMap) fillEntry(j int, k, v Value, h, slot uint32) {
	m.seq++
	at := uint32(2 * j)
	hdr := (*heap.ValueArrayHeader)(m.rt.refs.Ptr(m.entriesRef))
	if at+2 > hdr.InitLen {
		hdr.InitLen = at + 2
	}
	pair := (*[2]Value)(unsafe.Add(unsafe.Pointer(hdr), heap.ValueArrayHdrSize+uintptr(at)*heap.ValueSize))
	pair[0], pair[1] = k, v
	if hdr.Flags&heap.ColorMask != heap.ColorYoung && (!k.isImm() || !v.isImm()) {
		m.rt.heap.ElementBarrier(m.entriesRef, hdr, at) // the two lie on one card
	}
	if j < len(m.seqs) {
		m.seqs[j] = m.seq
	} else {
		m.seqs = append(m.seqs, m.seq)
	}
	m.index[slot] = mapSlot{hash: h, at: int32(j + 1)}
	m.size++
}

// rebuild drops deleted entries and makes the index again with room for at
// least as many entries again as are left.
//
// It runs when the index is half full, or the entries are half deleted, so
// its cost is a constant per entry added or deleted however large the
// collection grows.
//
// An index that only grows has a slot for every entry, with its hash,
// which the larger one is made from: hashing every key again had been half
// the hashing a Map filled from empty did.
//
// It reports whether Go had memory for it, and for the numbers of the entries: where not
// the collection is as it was.
func (m *jsMap) rebuild() bool {
	n := 8
	for n < 3*(m.size+1) {
		n <<= 1
	}
	var index []mapSlot
	if uint64(n)*8 >= m.rt.heap.AsksFrom() {
		if n, index = m.askForIndex(n); n == 0 {
			return false
		}
	}
	old := m.index
	compacted := m.size != m.entriesLen
	if compacted {
		m.compact()
	}
	if !compacted && n != len(old) && len(old) != 0 {
		// Skip an intermediate rebuild while the index is small.
		if len(old) <= 512 && n > len(old) && index == nil {
			n = max(n, 4*len(old))
		}
		// The index will accept n/2 entries before its next growth.
		// Reserve that many together to avoid copying the ordered list
		// again while filling the new index.
		if index == nil {
			index = make([]mapSlot, n)
		}
		if room := min(n/2, m.mostEntries()); m.entriesCap < room {
			entries := m.newEntries(room)
			m.index = index
			m.moveEntries(entries, room)
		} else {
			m.index = index
			m.rt.payloadResized(m.owner, m)
		}
		for _, s := range old {
			if s.at != 0 {
				m.place(s.hash, int(s.at-1))
			}
		}
		return true
	}
	if n == len(m.index) {
		clear(m.index)
	} else {
		if index == nil {
			index = make([]mapSlot, n)
		}
		m.index = index
		m.rt.payloadResized(m.owner, m)
	}
	if m.entriesRef != heap.RefNull {
		_, slots := m.entriesHdrSlots()
		for j := 0; j < m.entriesLen; j++ {
			m.place(keyHash(m.rt, slots[2*j]), j)
		}
	}
	return true
}

// askForIndex has Go make what rebuild needs for an index of n slots, where that is so large
// that Go may have no memory for it (heap.MakeForGo): the index, and room for the numbers of
// as many entries as will come to lie in it. It returns no slots where there is none, with
// nothing changed. An index that was to be shorter stays as it is then.
func (m *jsMap) askForIndex(n int) (int, []mapSlot) {
	if n == len(m.index) {
		return n, nil
	}
	grows := n > len(m.index)
	index := heap.MakeForGo[mapSlot](m.rt.heap, n, n, grows)
	if index == nil && !grows {
		return len(m.index), nil
	}
	if index == nil || grows && m.size == m.entriesLen && !m.roomForSeqs(min(n/2, m.mostEntries())) {
		return 0, nil
	}
	return n, index
}

// roomForSeqs has room for the numbers of room entries, and reports whether Go has the
// memory for it.
func (m *jsMap) roomForSeqs(room int) bool {
	if cap(m.seqs) >= room {
		return true
	}
	seqs := heap.MakeForGo[uint64](m.rt.heap, len(m.seqs), room, true)
	if seqs == nil {
		return false
	}
	copy(seqs, m.seqs)
	m.seqs = seqs
	return true
}

// noRoom stops the script, as there is no memory for one more entry.
func (m *jsMap) noRoom() bool {
	m.rt.stop(m.rt.SpentError())
	return false
}

// compact drops the deleted entries, keeping the others in their order.
func (m *jsMap) compact() {
	// A list that has emptied is given back rather than kept at the most it
	// ever held.
	shrinks, fewer := m.entriesCap > 64 && m.entriesCap > 4*m.size, heap.RefNull
	if shrinks && m.size > 0 {
		fewer = m.newEntries(m.size)
	}
	kept := 0
	if m.entriesRef != heap.RefNull && m.entriesLen > 0 {
		hdr := m.rt.heap.ValueArrayHeader(m.entriesRef)
		slots := unsafe.Slice(m.rt.heap.ValueArraySlotPtr(m.entriesRef, 0), 2*m.entriesLen)
		for j := 0; j < m.entriesLen; j++ {
			if Value(slots[2*j]).sameBits(deletedKey) {
				continue
			}
			if kept != j {
				slots[2*kept] = slots[2*j]     // store: told of below, where any is kept
				slots[2*kept+1] = slots[2*j+1] // store: as above
				m.seqs[kept] = m.seqs[j]
			}
			kept++
		}
		clear(slots[2*kept : 2*m.entriesLen])
		hdr.InitLen = uint32(2 * kept)
		if kept > 0 {
			m.rt.heap.StoreElemRange(m.entriesRef, 0, uint32(2*kept))
		}
	}
	m.entriesLen = kept
	m.seqs = m.seqs[:kept]
	if shrinks {
		if kept == 0 {
			m.growEntries(0)
		} else {
			m.moveEntries(fewer, kept)
			if seqs := heap.MakeForGo[uint64](m.rt.heap, kept, kept, false); seqs != nil {
				copy(seqs, m.seqs)
				m.seqs = seqs
			}
		}
	}
	m.gen++
}

func (m *jsMap) get(r *Runtime, k Value) (Value, bool) {
	// Mix keys held entirely in the value without calling keyHash.
	// A reference key cannot be a number, so it is already canonical.
	var j int
	if k.isImmKey() {
		k = canonicalKey(k)
		j, _ = m.find(k, mixHash(k.immBits()))
	} else {
		j, _ = m.find(k, keyHash(r, k))
	}
	if j >= 0 {
		return m.entryVal(j), true
	}
	return Undefined, false
}

// set is Map.prototype.set's, and reports whether m has the entry (add).
func (m *jsMap) set(r *Runtime, k, v Value) bool {
	k = canonicalKey(k)
	h := keyHash(r, k)
	j, slot := m.find(k, h)
	if j >= 0 {
		// Re-setting an existing key updates the value and keeps its position.
		r.heap.StoreElem(m.entriesRef, uint32(2*j+1), v.HeapValue())
		return true
	}
	return m.add(k, v, h, slot)
}

// addValue is Set.prototype.add's: v, canonical, as both key and value,
// which is what a Set's entries iterator reports, unless it is there. It reports whether
// m has it (add).
func (m *jsMap) addValue(v Value) bool {
	v = canonicalKey(v)
	h := keyHash(m.rt, v)
	j, slot := m.find(v, h)
	return j >= 0 || m.add(v, v, h, slot)
}

func (m *jsMap) delete(k Value) bool {
	j := m.lookup(k)
	if j < 0 {
		return false
	}
	// Tombstone rather than remove, so that an iteration in progress keeps its
	// position in the entry list. Neither deletedKey nor Undefined is a heap
	// reference, so writing directly does not dirty a card.
	p := (*[2]Value)(unsafe.Pointer(m.rt.heap.ValueArraySlotPtr(m.entriesRef, uint32(2*j))))
	p[0], p[1] = deletedKey, Undefined
	m.size--
	if dead := m.entriesLen - m.size; dead >= 16 && dead > m.size {
		m.rebuild() // whose index is no longer than there is: nothing is refused
	}
	return true
}

func (m *jsMap) clear() {
	// What an iterator in progress sees next is whatever is added from now
	// on, which the new generation tells it.
	if m.entriesCap > 64 {
		m.entriesRef = heap.RefNull
		m.entriesLen = 0
		m.entriesCap = 0
		m.seqs = nil
		m.index = nil
		m.rt.payloadResized(m.owner, m)
	} else {
		if m.entriesRef != heap.RefNull && m.entriesLen > 0 {
			slots := unsafe.Slice(m.rt.heap.ValueArraySlotPtr(m.entriesRef, 0), 2*m.entriesLen)
			clear(slots)
			m.rt.heap.ValueArrayHeader(m.entriesRef).InitLen = 0
		}
		m.entriesLen = 0
		m.seqs = m.seqs[:0]
		clear(m.index)
	}
	m.size = 0
	m.gen++
}

// mapCursor is a place in a collection's entries, for walking them in order
// while what the walk calls may add, delete, clear or compact.
//
// A deleted entry stays where it is until a compaction, so the place is an
// index into the list; a compaction moves the entries after it, so the place
// is also the seq of the last entry given, which finds it again in a list
// still in seq order.
type mapCursor struct {
	i    int
	gen  uint32
	last uint64
}

// next is the place in entries of the next live entry, or -1 at the end.
func (m *jsMap) next(c *mapCursor) int {
	if c.gen != m.gen {
		c.gen = m.gen
		c.i = sort.Search(m.entriesLen, func(j int) bool { return m.seqs[j] > c.last })
	}
	for c.i < m.entriesLen {
		j := c.i
		c.i++
		if !m.entryDeleted(j) {
			c.last = m.seqs[j]
			return j
		}
	}
	return -1
}

// mapUpsertStore is a Map's storage or a WeakMap's, which getOrInsertComputed
// serves both of.
type mapUpsertStore interface {
	get(*Runtime, Value) (Value, bool)
	set(*Runtime, Value, Value) bool
}

// getOrInsertComputed is the shared body of Map's and WeakMap's method once
// the receiver, the key and the callback have been checked.
//
// The callback may itself have added the key, and its result still wins: set
// overwrites the value in the position the callback gave the entry.
func (r *Runtime) getOrInsertComputed(m mapUpsertStore, key, cb Value) (Value, error) {
	if v, ok := m.get(r, key); ok {
		return v, nil
	}
	v, err := r.callDirect(cb, Undefined, []Value{key})
	if err != nil {
		return Undefined, err
	}
	m.set(r, key, v)
	return v, r.stopped
}

// mapOf recovers the storage from a receiver, checking the class so that a
// method called on the wrong kind of object reports it.
func (r *Runtime) mapOf(this Value, class Class, name string) (*jsMap, error) {
	if !this.IsObject() || r.objClass(this.Object()) != class {
		return nil, r.throwTypeError("%s called on an incompatible receiver", name)
	}
	m, ok := r.objData(this.Object()).(*jsMap)
	if !ok {
		return nil, r.throwTypeError("%s called on an uninitialized collection", name)
	}
	return m, nil
}

// weakMapOf is mapOf for a WeakMap.
func (r *Runtime) weakMapOf(this Value, name string) (*weakMap, error) {
	if !this.IsObject() || r.objClass(this.Object()) != ClassWeakMap {
		return nil, r.throwTypeError("%s called on an incompatible receiver", name)
	}
	m, ok := r.objData(this.Object()).(*weakMap)
	if !ok {
		return nil, r.throwTypeError("%s called on an uninitialized collection", name)
	}
	return m, nil
}

// weakSetOf is mapOf for a WeakSet.
func (r *Runtime) weakSetOf(this Value, name string) (*weakSet, error) {
	if !this.IsObject() || r.objClass(this.Object()) != ClassWeakSet {
		return nil, r.throwTypeError("%s called on an incompatible receiver", name)
	}
	s, ok := r.objData(this.Object()).(*weakSet)
	if !ok {
		return nil, r.throwTypeError("%s called on an uninitialized collection", name)
	}
	return s, nil
}

func (r *Runtime) initMapBuiltins() {
	r.initMapIteratorProto(r.proto.mapIter, "Map Iterator")
	r.initMapIteratorProto(r.proto.setIter, "Set Iterator")
	r.initArrayIteratorProto()
	r.initStringIteratorProto()
	r.initRegExpStringIteratorProto()

	r.proto.mapProto = r.newObj(r.proto.object, ClassObject)
	p := r.proto.mapProto

	ctor := r.newCtor("Map", 0, p, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if err := rt.requireNew("Map"); err != nil {
			return Undefined, err
		}
		proto, err := rt.protoFromNewTargetErr(rt.proto.mapProto)
		if err != nil {
			return Undefined, err
		}
		o := rt.emptyCollection(collectionMap, proto)
		// An iterable argument seeds the map with its [key, value] pairs,
		// through the object's own set method: a subclass that overrides it
		// sees every entry go by.
		if err := rt.seedFromEntries(o, arg(args, 0), "set"); err != nil {
			return Undefined, err
		}
		return Obj(o), nil
	})
	r.defSpecies(ctor)
	r.noteCollection(collectionMap, ctor, p)

	// Map.groupBy differs from Object.groupBy in what it returns: a Map can be
	// keyed by anything, where an object's keys are strings and symbols only.
	r.defMethod(ctor, "groupBy", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		cb := arg(args, 1)
		if !rt.isCallable(cb) {
			return Undefined, rt.throwTypeError("Map.groupBy requires a function")
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		o := rt.newObj(rt.proto.mapProto, ClassMap)
		rt.heap.PinValue(Obj(o).HeapValue())
		m := newJSMap(rt)
		rt.objSetData(o, m)
		i := 0
		err := rt.iterate(arg(args, 0), func(v Value) error {
			key, err := rt.callDirect(cb, Undefined, []Value{v, Int(i)})
			i++
			if err != nil {
				return err
			}
			key = normalizeZero(key)
			group, ok := m.get(rt, key)
			if !ok {
				isc := rt.heap.OpenHandleScope()
				rt.heap.PinValue(key.HeapValue())
				rt.heap.PinValue(v.HeapValue())
				arr := rt.newArrayFrom([]Value{v})
				m.set(rt, key, Obj(arr))
				rt.heap.CloseHandleScope(isc)
				return rt.stopped
			}
			if group.IsObject() {
				return rt.appendResult(group.Object(), v)
			}
			return nil
		})
		if err != nil {
			return Undefined, err
		}
		return Obj(o), nil
	})
	_ = ctor

	r.defMethod(p, "get", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassMap, "Map.prototype.get")
		if err != nil {
			return Undefined, err
		}
		v, _ := m.get(rt, arg(args, 0))
		return v, nil
	})
	r.defMethod(p, "set", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassMap, "Map.prototype.set")
		if err != nil {
			return Undefined, err
		}
		m.set(rt, arg(args, 0), arg(args, 1))
		// set returns the map, which is what makes chaining work.
		return this, rt.stopped
	})
	r.defMethod(p, "getOrInsert", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassMap, "Map.prototype.getOrInsert")
		if err != nil {
			return Undefined, err
		}
		key := normalizeZero(arg(args, 0))
		if v, ok := m.get(rt, key); ok {
			return v, nil
		}
		v := arg(args, 1)
		m.set(rt, key, v)
		return v, rt.stopped
	})
	r.defMethod(p, "getOrInsertComputed", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassMap, "Map.prototype.getOrInsertComputed")
		if err != nil {
			return Undefined, err
		}
		cb := arg(args, 1)
		if !rt.isCallable(cb) {
			return Undefined, rt.throwTypeError("Map.prototype.getOrInsertComputed requires a function")
		}
		key := normalizeZero(arg(args, 0))
		return rt.getOrInsertComputed(m, key, cb)
	})
	r.defMethod(p, "has", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassMap, "Map.prototype.has")
		if err != nil {
			return Undefined, err
		}
		_, ok := m.get(rt, arg(args, 0))
		return Bool(ok), nil
	})
	r.defMethod(p, "delete", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassMap, "Map.prototype.delete")
		if err != nil {
			return Undefined, err
		}
		return Bool(m.delete(arg(args, 0))), nil
	})
	r.defMethod(p, "clear", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassMap, "Map.prototype.clear")
		if err != nil {
			return Undefined, err
		}
		m.clear()
		return Undefined, nil
	})
	r.defGetter(p, "size", func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassMap, "Map.prototype.size")
		if err != nil {
			return Undefined, err
		}
		return Int(m.size), nil
	})
	sizeLeaves(r, p, elemMapSize)
	r.defMethod(p, "forEach", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassMap, "Map.prototype.forEach")
		if err != nil {
			return Undefined, err
		}
		cb := arg(args, 0)
		if !rt.isCallable(cb) {
			return Undefined, rt.throwTypeError("Map.prototype.forEach requires a function")
		}
		// The arguments are the same three every time, so the list they go in
		// is made once rather than per entry: a callee may not keep it, any
		// more than it may keep the interpreter's own stack.
		var argv [3]Value
		// The cursor takes each step from where the collection now is,
		// because the callback may add entries, which the specification
		// requires the iteration to visit, or delete them.
		var c mapCursor
		for i := m.next(&c); i >= 0; i = m.next(&c) {
			k, val := m.entryPair(i)
			argv[0], argv[1], argv[2] = val, k, this
			if _, err := rt.callDirect(cb, arg(args, 1), argv[:]); err != nil {
				return Undefined, err
			}
		}
		return Undefined, nil
	})

	// get, has, set and delete are applied without a frame where they can be.
	for name, op := range map[string]uint8{"get": elemMapGet, "has": elemMapHas, "set": elemMapSet, "delete": elemMapDelete} {
		setElemOp(r, r.objGetOwn(p, r.atoms.intern(name)).value().Object(), op)
	}

	r.defMapIterator(p, ClassMap, "entries", mapIterEntries)
	r.defMapIterator(p, ClassMap, "keys", mapIterKeys)
	r.defMapIterator(p, ClassMap, "values", mapIterValues)
	// A Map iterates as its entries: the same function object, not another one
	// that does the same thing, which a script can tell apart.
	r.aliasMethod(p, r.atoms.internSymbol(r.wellKnown.iterator), "entries")
	noteMapWalk[struct{}](r, 0, p, r.proto.mapIter, mapIterEntries)
	r.defToStringTag(p, "Map")
}

func (r *Runtime) initSetBuiltins() {
	r.proto.setProto = r.newObj(r.proto.object, ClassObject)
	p := r.proto.setProto

	setCtor := r.newCtor("Set", 0, p, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if err := rt.requireNew("Set"); err != nil {
			return Undefined, err
		}
		proto, err := rt.protoFromNewTargetErr(rt.proto.setProto)
		if err != nil {
			return Undefined, err
		}
		o := rt.emptyCollection(collectionSet, proto)
		if err := rt.seedFromValues(o, arg(args, 0), "add"); err != nil {
			return Undefined, err
		}
		return Obj(o), nil
	})
	r.defSpecies(setCtor)
	r.noteCollection(collectionSet, setCtor, p)

	r.defMethod(p, "add", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassSet, "Set.prototype.add")
		if err != nil {
			return Undefined, err
		}
		m.addValue(arg(args, 0))
		return this, rt.stopped
	})
	r.defMethod(p, "has", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassSet, "Set.prototype.has")
		if err != nil {
			return Undefined, err
		}
		_, ok := m.get(rt, arg(args, 0))
		return Bool(ok), nil
	})
	// add and has are applied without a frame where they can be, and delete
	// once it is made.
	for name, op := range map[string]uint8{"add": elemSetAdd, "has": elemSetHas} {
		setElemOp(r, r.objGetOwn(p, r.atoms.intern(name)).value().Object(), op)
	}
	r.defMethod(p, "delete", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassSet, "Set.prototype.delete")
		if err != nil {
			return Undefined, err
		}
		return Bool(m.delete(arg(args, 0))), nil
	})
	setElemOp(r, r.objGetOwn(p, r.atoms.intern("delete")).value().Object(), elemSetDelete)
	r.defMethod(p, "clear", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassSet, "Set.prototype.clear")
		if err != nil {
			return Undefined, err
		}
		m.clear()
		return Undefined, nil
	})
	r.defGetter(p, "size", func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassSet, "Set.prototype.size")
		if err != nil {
			return Undefined, err
		}
		return Int(m.size), nil
	})
	sizeLeaves(r, p, elemSetSize)
	r.defMethod(p, "forEach", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, ClassSet, "Set.prototype.forEach")
		if err != nil {
			return Undefined, err
		}
		cb := arg(args, 0)
		if !rt.isCallable(cb) {
			return Undefined, rt.throwTypeError("Set.prototype.forEach requires a function")
		}
		var argv [3]Value
		var c mapCursor
		for i := m.next(&c); i >= 0; i = m.next(&c) {
			k, val := m.entryPair(i)
			argv[0], argv[1], argv[2] = val, k, this
			if _, err := rt.callDirect(cb, arg(args, 1), argv[:]); err != nil {
				return Undefined, err
			}
		}
		return Undefined, nil
	})

	r.defMapIterator(p, ClassSet, "values", mapIterValues)
	r.defMapIterator(p, ClassSet, "entries", mapIterEntries)
	// A Set's keys are its values, and it iterates as them -- the same function
	// object each time, which is what a script comparing them sees.
	r.aliasMethod(p, r.atoms.intern("keys"), "values")
	r.aliasMethod(p, r.atoms.internSymbol(r.wellKnown.iterator), "values")
	noteMapWalk[struct{}](r, 1, p, r.proto.setIter, mapIterValues)
	r.initSetOps(p)
	r.defToStringTag(p, "Set")
}

func weakMapCtorFn(rt *Runtime, _ Value, args []Value) (Value, error) {
	if err := rt.requireNew("WeakMap"); err != nil {
		return Undefined, err
	}
	wmProto := rt.capture(0).Object()
	proto, err := rt.protoFromNewTargetErr(wmProto)
	if err != nil {
		return Undefined, err
	}
	o := rt.emptyCollection(collectionWeakMap, proto)
	// An iterable of [key, value] pairs populates it, exactly as for Map.
	if err := rt.seedFromEntries(o, arg(args, 0), "set"); err != nil {
		return Undefined, err
	}
	return Obj(o), nil
}

func weakSetCtorFn(rt *Runtime, _ Value, args []Value) (Value, error) {
	if err := rt.requireNew("WeakSet"); err != nil {
		return Undefined, err
	}
	wsProto := rt.capture(0).Object()
	proto, err := rt.protoFromNewTargetErr(wsProto)
	if err != nil {
		return Undefined, err
	}
	o := rt.emptyCollection(collectionWeakSet, proto)
	if err := rt.seedFromValues(o, arg(args, 0), "add"); err != nil {
		return Undefined, err
	}
	return Obj(o), nil
}

func (r *Runtime) initWeakCollections() {
	// WeakMap and WeakSet accept objects and unregistered symbols as keys.
	wmProto := r.newObj(r.proto.object, ClassObject)
	r.noteCollection(collectionWeakMap, r.newCtorWith("WeakMap", 0, wmProto, weakMapCtorFn, Obj(wmProto)), wmProto)
	r.defMethod(wmProto, "get", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.weakMapOf(this, "WeakMap.prototype.get")
		if err != nil {
			return Undefined, err
		}
		v, _ := m.get(rt, arg(args, 0))
		return v, nil
	})
	r.defMethod(wmProto, "set", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.weakMapOf(this, "WeakMap.prototype.set")
		if err != nil {
			return Undefined, err
		}
		k := arg(args, 0)
		if !rt.canBeWeak(k) {
			return Undefined, rt.throwTypeError(
				"a WeakMap key must be an object or an unregistered symbol")
		}
		m.set(rt, k, arg(args, 1))
		return this, rt.stopped
	})
	r.defMethod(wmProto, "getOrInsert", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.weakMapOf(this, "WeakMap.prototype.getOrInsert")
		if err != nil {
			return Undefined, err
		}
		k := arg(args, 0)
		if !rt.canBeWeak(k) {
			return Undefined, rt.throwTypeError(
				"a WeakMap key must be an object or an unregistered symbol")
		}
		if v, ok := m.get(rt, k); ok {
			return v, nil
		}
		v := arg(args, 1)
		m.set(rt, k, v)
		return v, rt.stopped
	})
	r.defMethod(wmProto, "getOrInsertComputed", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.weakMapOf(this, "WeakMap.prototype.getOrInsertComputed")
		if err != nil {
			return Undefined, err
		}
		// The key is checked before the callback, the reverse of Map, whose
		// every key is acceptable.
		k := arg(args, 0)
		if !rt.canBeWeak(k) {
			return Undefined, rt.throwTypeError(
				"a WeakMap key must be an object or an unregistered symbol")
		}
		cb := arg(args, 1)
		if !rt.isCallable(cb) {
			return Undefined, rt.throwTypeError("WeakMap.prototype.getOrInsertComputed requires a function")
		}
		return rt.getOrInsertComputed(m, k, cb)
	})
	r.defMethod(wmProto, "has", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.weakMapOf(this, "WeakMap.prototype.has")
		if err != nil {
			return Undefined, err
		}
		_, ok := m.get(rt, arg(args, 0))
		return Bool(ok), nil
	})
	r.defMethod(wmProto, "delete", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.weakMapOf(this, "WeakMap.prototype.delete")
		if err != nil {
			return Undefined, err
		}
		return Bool(m.delete(rt, arg(args, 0))), nil
	})
	// A WeakMap's methods are applied without a frame where they can be.
	for name, op := range map[string]uint8{"get": elemWeakMapGet, "has": elemWeakMapHas, "set": elemWeakMapSet, "delete": elemWeakMapDelete} {
		setElemOp(r, r.objGetOwn(wmProto, r.atoms.intern(name)).value().Object(), op)
	}
	r.defToStringTag(wmProto, "WeakMap")

	wsProto := r.newObj(r.proto.object, ClassObject)
	r.noteCollection(collectionWeakSet, r.newCtorWith("WeakSet", 0, wsProto, weakSetCtorFn, Obj(wsProto)), wsProto)
	r.defMethod(wsProto, "add", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := rt.weakSetOf(this, "WeakSet.prototype.add")
		if err != nil {
			return Undefined, err
		}
		v := arg(args, 0)
		if !rt.canBeWeak(v) {
			return Undefined, rt.throwTypeError(
				"a WeakSet value must be an object or an unregistered symbol")
		}
		// The set keeps only a weak reference to v, so being a member keeps
		// nothing alive.
		s.add(rt, v)
		return this, rt.stopped
	})
	r.defMethod(wsProto, "has", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := rt.weakSetOf(this, "WeakSet.prototype.has")
		if err != nil {
			return Undefined, err
		}
		return Bool(s.has(rt, arg(args, 0))), nil
	})
	r.defMethod(wsProto, "delete", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := rt.weakSetOf(this, "WeakSet.prototype.delete")
		if err != nil {
			return Undefined, err
		}
		return Bool(s.delete(rt, arg(args, 0))), nil
	})
	// A WeakSet's methods are applied without a frame where they can be.
	for name, op := range map[string]uint8{"has": elemWeakSetHas, "add": elemWeakSetAdd, "delete": elemWeakSetDelete} {
		setElemOp(r, r.objGetOwn(wsProto, r.atoms.intern(name)).value().Object(), op)
	}
	r.defToStringTag(wsProto, "WeakSet")
}

// mapIterKind selects what a collection iterator yields.
type mapIterKind uint8

const (
	mapIterKeys mapIterKind = iota
	mapIterValues
	mapIterEntries
)

// defMapIterator defines one of the keys/values/entries methods.
func (r *Runtime) defMapIterator(p Object, class Class, name string, kind mapIterKind) {
	r.defMethod(p, name, 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		m, err := rt.mapOf(this, class, name)
		if err != nil {
			return Undefined, err
		}
		proto := rt.proto.mapIter
		if class == ClassSet {
			proto = rt.proto.setIter
		}
		return rt.newMapIterator(m, kind, proto), nil
	})
}

// mapIterData is where a Map or Set iterator is in its collection.
//
// The cursor is a place in the entry list rather than a snapshot, so an
// entry added during iteration is visited and one deleted during it is skipped,
// which is what the specification requires.
type mapIterData struct {
	m    *jsMap
	kind mapIterKind
	at   mapCursor
	// done marks an iterator that reached the end. It stays done even if the
	// collection grows afterwards: an exhausted iterator is finished with,
	// rather than waiting for more.
	done bool
}

// newMapIterator returns an iterator over a collection's live entries.
//
// Its next method lives on the shared prototype rather than on the iterator, so
// that every iterator of a kind has the same one -- which a script can check,
// and which is what makes the prototype worth having.
func (r *Runtime) newMapIterator(m *jsMap, kind mapIterKind, proto Object) Value {
	d := &mapIterData{m: m, kind: kind}
	return Obj(r.newObjWith(proto, ClassIterator, objExtensible, d, unsafe.Sizeof(*d)))
}

// initMapIteratorProto fills in %MapIteratorPrototype% or
// %SetIteratorPrototype%, which differ only in the tag they report.
func (r *Runtime) initMapIteratorProto(proto Object, tag string) {
	next := r.defMethod(proto, "next", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, err := rt.mapIterOf(this, tag)
		if err != nil {
			return Undefined, err
		}
		v, ok := rt.mapIterStep(d)
		return Obj(rt.iterResult(v, !ok)), nil
	})
	r.objFn(next).iterNext = iterNextMap
	r.objSetOwnRaw(proto, r.atoms.internSymbol(r.wellKnown.toStringTag), Str(r.newString(tag)), propConfigurable)
}

// mapIterStep is a Map or Set iterator's next, as its value and false once it
// is done, without the result object.
func (r *Runtime) mapIterStep(d *mapIterData) (Value, bool) {
	i := -1
	if !d.done {
		i = d.m.next(&d.at)
	}
	if i < 0 {
		d.done = true
		return Undefined, false
	}
	k, v := d.m.entryPair(i)
	switch d.kind {
	case mapIterKeys:
		return k, true
	case mapIterValues:
		return v, true
	}
	return Obj(r.newArrayFrom([]Value{k, v})), true
}

// mapIterOf recovers an iterator's state, refusing anything else.
func (r *Runtime) mapIterOf(this Value, tag string) (*mapIterData, error) {
	if this.IsObject() {
		if d, ok := r.objData(this.Object()).(*mapIterData); ok {
			return d, nil
		}
	}
	return nil, r.throwTypeError("%s.prototype.next called on an incompatible receiver", tag)
}

// protoFromNewTargetErr resolves the prototype a constructed object should
// have, which is GetPrototypeFromConstructor: new.target's prototype, or the
// fallback's counterpart in new.target's realm.
//
// A subclass's instance needs it before the constructor finishes, because the
// constructor reads the method it adds entries through from the object -- and
// that method is the subclass's when the subclass overrode it.
func (r *Runtime) protoFromNewTargetErr(fallback Object) (Object, error) {
	nt := r.newTarget()
	if !nt.IsObject() {
		return fallback, nil
	}
	// Recorded so that the construct that called this does not read the same
	// property again on its way out: a prototype getter would see both.
	r.usedNewTargetProto = true
	p, err := r.prototypeOf(nt)
	if err != nil {
		return 0, err
	}
	if !p.IsObject() {
		// The fallback is new.target's realm's, which is not always the
		// constructor's.
		return r.protoForNewTarget(nt.Object(), fallback)
	}
	return p.Object(), nil
}

// collectionAdder reads the method a collection constructor adds through.
//
// It comes from the object rather than from the intrinsic prototype, so a
// subclass that overrides add or set sees every entry the constructor was
// given.
func (r *Runtime) collectionAdder(o Object, name string) (Value, error) {
	adder, err := r.getProp(o, r.atoms.intern(name), Obj(o))
	if err != nil {
		return Undefined, err
	}
	if !r.isCallable(adder) {
		return Undefined, r.throwTypeError("%s is not callable", name)
	}
	return adder, nil
}

// seedFromValues fills a set-like collection from an iterable, one call to its
// own adder per value.
func (r *Runtime) seedFromValues(o Object, src Value, name string) error {
	if src.IsNullish() {
		return nil
	}
	adder, err := r.collectionAdder(o, name)
	if err != nil {
		return err
	}
	return seedSet[struct{}](r, o, src, adder.Object())
}

// seedSet uses this realm's intrinsic add when possible. The adder
// on a Set adds each value without a frame, as the add would, while no
// interrupt is due, the frame limit is not reached and nothing meters; any
// other adder, of a subclass or replaced on the prototype, is called.
func seedSet[_ any](r *Runtime, o Object, src Value, adder Object) error {
	if fd := r.objFn(adder); r.objClass(o) == ClassSet && fd != nil && fd.elemOp == elemSetAdd &&
		fd.native != nil && !fd.bound && fd.realm == r.Realm && r.meter == nil {
		m := r.objData(o).(*jsMap)
		add := func(v Value) error {
			if r.frameDepth < r.maxFrames && r.meter == nil && r.interruptCounter > 1 {
				r.interruptCounter--
				if !m.addValue(v) {
					return r.stopped
				}
				return nil
			}
			_, err := r.call1(adder, Obj(o), v)
			return err
		}
		return seedArray[struct{}](r, src, m, add, seedSetPrefix[struct{}])
	}
	return r.iterate(src, func(v Value) error {
		_, err := r.call1(adder, Obj(o), v)
		return err
	})
}

// seedCache caches the entries header, slot slice, age flag, and seqs slice
// across a bulk constructor seeding pass so per-entry probes avoid repeated
// ValueArray header lookups and InitLen/seqs header stores.
type seedCache struct {
	m     *jsMap
	hdr   *heap.ValueArrayHeader
	slots []Value
	seqs  []uint64
	old   bool
}

func (sc *seedCache) refresh() {
	if sc.m.entriesRef == heap.RefNull {
		sc.hdr, sc.slots, sc.seqs, sc.old = nil, nil, nil, false
		return
	}
	sc.hdr, sc.slots = sc.m.entriesHdrSlots() // elems: put reads them again after it has grown the entries, and nothing between runs a script
	sc.old = sc.hdr.Flags&heap.ColorMask != heap.ColorYoung
	sc.seqs = sc.m.seqs[:sc.m.entriesCap]
}

func (sc *seedCache) flush() {
	if sc.hdr != nil {
		sc.hdr.InitLen = uint32(2 * sc.m.entriesLen)
		sc.m.seqs = sc.seqs[:sc.m.entriesLen]
	}
}

// put probes the index as find does, and fills the reserved space at the first
// empty slot in the same pass. Only growth needs add. A duplicate updates a Map
// but leaves a Set alone, including the first key's representation. It reports whether
// there was room (add).
func (sc *seedCache) put(k, v Value, h uint32, replace bool) bool {
	m := sc.m
	if sc.hdr == nil {
		added := m.add(k, v, h, 0)
		sc.refresh()
		return added
	}
	mask := uint32(len(m.index) - 1)
	slot := h & mask
	for {
		s := m.index[slot]
		if s.at == 0 {
			break
		}
		if s.hash == h {
			j := int(s.at - 1)
			stored := sc.slots[2*j]
			if stored.sameBits(k) || equalKeyContent(m.rt, stored, k) {
				if replace {
					sc.slots[2*j+1] = v
					if sc.old && !v.isImm() {
						m.rt.heap.ElementBarrier(m.entriesRef, sc.hdr, uint32(2*j+1))
					}
				}
				return true
			}
		}
		slot = (slot + 1) & mask
	}
	j := m.entriesLen
	if j == m.entriesCap || j >= len(m.index)/2 {
		sc.flush()
		added := m.add(k, v, h, slot)
		sc.refresh()
		return added
	}
	m.seq++
	sc.slots[2*j] = k
	sc.slots[2*j+1] = v
	if sc.old && (!k.isImm() || !v.isImm()) {
		m.rt.heap.ElementBarrier(m.entriesRef, sc.hdr, uint32(2*j))
	}
	sc.seqs[j] = m.seq
	m.index[slot] = mapSlot{hash: h, at: int32(j + 1)}
	m.entriesLen = j + 1
	m.size++
	return true
}

// seedSetPrefix adds elems, a dense array's elements, to m, a new Set's
// storage, up to the first hole or the first there is no room for, and returns how
// many it added. The first
// 128 are hashed first, counting the buckets of 256 their hashes occupy:
// each occupied bucket is a distinct value, and collisions only lower the
// count, so the table and the entries are made at once at the tier
// ordinary growth must reach for them (jsMap's rebuild), never past it.
func seedSetPrefix[_ any](m *jsMap, elems []Value) int {
	var hashes [128]uint32
	var occupied [4]uint64
	n := min(len(elems), len(hashes))
	for i, v := range elems[:n] {
		if isHole(v) {
			n = i
			break
		}
		h := keyHash(m.rt, canonicalKey(v))
		hashes[i] = h
		occupied[h>>6&3] |= 1 << (h & 63)
	}
	reservePrefix[struct{}](m, occupied)
	sc := seedCache{m: m}
	sc.refresh()
	for i, v := range elems[:n] {
		v = canonicalKey(v)
		sc.put(v, v, hashes[i], false) // these few fit
	}
	for n < len(elems) && !isHole(elems[n]) {
		v := canonicalKey(elems[n])
		if !sc.put(v, v, keyHash(m.rt, v), false) {
			break
		}
		n++
	}
	sc.flush()
	return n
}

// reservePrefix sizes the first table from a lower bound on distinct keys.
func reservePrefix[_ any](m *jsMap, occupied [4]uint64) {
	if len(m.index) == 0 && occupied != [4]uint64{} {
		distinct := 0
		for _, w := range occupied {
			distinct += bits.OnesCount64(w)
		}
		// rebuild starts at eight slots, grows small indexes
		// fourfold and fills at most half the slots. In the
		// first tier append grows the entries separately.
		room := 4
		for room < distinct {
			room *= 4
		}
		m.index = make([]mapSlot, room*2) // 512 at the most, of 128 keys
		if room == 4 {
			room = 1 << bits.Len(uint(distinct-1))
		}
		m.growEntries(room)
	}
}

// Only present own data elements can be inspected ahead of insertion.
// Leave the first other entry to the iterator, which may call a getter
// or close on an abrupt completion.
func (r *Runtime) denseEntry(item Value) []Value {
	if item.IsObject() {
		if h := r.head(item.Object()); headClass(h) == ClassArray && headFlags(h)&objHasSparseElements == 0 {
			if e := r.headElems(h); len(e) >= 2 && !holeAt(&e[0]) && !holeAt(&e[1]) {
				return e
			}
		}
	}
	return nil
}

// seedMapPrefix hashes a bounded batch as seedSetPrefix does. A repeated
// key changes the value at its original position.
func seedMapPrefix[_ any](m *jsMap, elems []Value) int {
	var hashes [128]uint32
	var pairs [128][2]Value
	var occupied [4]uint64
	n := min(len(elems), len(hashes))
	for i, item := range elems[:n] {
		e := m.rt.denseEntry(item)
		if e == nil {
			n = i
			break
		}
		k := canonicalKey(e[0])
		h := keyHash(m.rt, k)
		hashes[i] = h
		pairs[i] = [2]Value{k, e[1]}
		occupied[h>>6&3] |= 1 << (h & 63)
	}
	reservePrefix[struct{}](m, occupied)
	sc := seedCache{m: m}
	sc.refresh()
	for i := range n {
		sc.put(pairs[i][0], pairs[i][1], hashes[i], true) // these few fit
	}
	for n < len(elems) {
		e := m.rt.denseEntry(elems[n])
		if e == nil {
			break
		}
		k := canonicalKey(e[0])
		if !sc.put(k, e[1], keyHash(m.rt, k), true) {
			break
		}
		n++
	}
	sc.flush()
	return n
}

// seedFromEntries fills a map-like collection from an iterable of two-element
// entries, one call to its own adder per entry.
func (r *Runtime) seedFromEntries(o Object, src Value, name string) error {
	if src.IsNullish() {
		return nil
	}
	adder, err := r.collectionAdder(o, name)
	if err != nil {
		return err
	}
	var m *jsMap
	if fd := r.objFn(adder.Object()); r.objClass(o) == ClassMap && fd != nil && fd.elemOp == elemMapSet &&
		fd.native != nil && !fd.bound && fd.realm == r.Realm && r.meter == nil {
		m = r.objData(o).(*jsMap)
	}
	return r.eachEntry(src, o, adder, m)
}

// aliasMethod gives a prototype a second name for a method it already has,
// sharing the one function object rather than making another that behaves the
// same: `Set.prototype.keys === Set.prototype.values` is observable.
func (r *Runtime) aliasMethod(p Object, key Atom, from string) {
	src := r.objGetOwn(p, r.atoms.intern(from))
	if !src.ok() {
		return
	}
	r.objSetOwnRaw(p, key, src.value(), propWritable|propConfigurable)
}

// eachEntry walks an iterable of two-element entries, which is the shape Map
// and WeakMap take. When m is non-nil (this realm's intrinsic Map.prototype.set),
// it elides the native frame unless an interrupt, frame limit or metering is due.
func (r *Runtime) eachEntry(v Value, o Object, adder Value, m *jsMap) error {
	visit := func(k, val Value) error {
		if m != nil && r.frameDepth < r.maxFrames && r.meter == nil && r.interruptCounter > 1 {
			r.interruptCounter--
			if !m.set(r, k, val) {
				return r.stopped
			}
			return nil
		}
		_, err := r.call2(adder, Obj(o), k, val)
		return err
	}
	step := func(item Value) error {
		if !item.IsObject() {
			return r.throwTypeError("a collection entry must be an object")
		}
		if e := r.denseEntry(item); e != nil {
			return visit(e[0], e[1])
		}
		k, err := r.getValueProp(item, r.atoms.indexAtom(0))
		if err != nil {
			return err
		}
		val, err := r.getValueProp(item, r.atoms.indexAtom(1))
		if err != nil {
			return err
		}
		return visit(k, val)
	}
	if m != nil {
		return seedArray[struct{}](r, v, m, step, seedMapPrefix[struct{}])
	}
	return r.iterate(v, step)
}

// seedArray lets the intrinsic Map and Set constructors consume a prefix
// before continuing with the iterator at the first unconsumed element.
func seedArray[_ any](r *Runtime, src Value, m *jsMap, visit func(Value) error, prefix func(*jsMap, []Value) int) error {
	// A present element costs two ticks for next and the read,
	// one for the adder. Stop before a hole or interrupt and resume
	// the same iterator, with next captured before any getter.
	if a := r.plainArray(src); a != 0 && r.debug == nil && r.frameDepth < r.maxFrames &&
		r.interruptCounter > 4 && r.usesIntrinsicArrayIterator(a) {
		// The prefix runs no script. Leave a tick for values and only
		// make its iterator if the walk can be observed, including at
		// an interrupt on the final next.
		elems := r.objElems(a)
		count := min(len(elems), (r.interruptCounter-2)/3)
		used := prefix(m, elems[:count])
		r.interruptCounter -= 3 * used
		if used == len(elems) && r.interruptCounter > 2 {
			r.interruptCounter -= 2 // values and the final next
			return nil
		}
		it, err := r.call(Obj(r.arrayValuesFn), src, nil)
		if err != nil {
			return err
		}
		d := r.objData(it.Object()).(*arrayIterData)
		d.i = int64(used)
		return iterateArraySteps[struct{}](r, it, Obj(r.arrayIterNextFn), visit)
	}
	return r.iterate(src, visit)
}
