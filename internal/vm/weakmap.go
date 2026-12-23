package vm

import (
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"
	"weak"
)

// WeakMap.
//
// An entry of a WeakMap is an ephemeron: its value is alive while both the map
// and the key are, and the entry alone keeps neither alive. In particular a
// value that refers to its own key, directly or through anything else, must
// not keep that key alive -- the common case of a WeakMap holding data about
// objects, some of which point back at the object they describe.
//
// Go's collector has no ephemerons. A map that held its keys weakly and its
// values strongly, as this one once did, kept such a key alive through its
// own value for as long as the map lived. So the value is held by the key
// instead: every object or symbol that is a key of some WeakMap carries a
// weakMapRefs, its values in each map it is a key of, under the map's
// weakMapState. A value is then reachable through its key, which is all the
// collector has to see: once nothing else reaches the key, the key, its
// weakMapRefs and the values in it go together, whatever the values refer to.
//
// That leaves the map's own death. Its values are on keys that may well live
// on, and they must not outlive the map. So the map keeps a weak reference to
// each of its keys, and runtime.AddCleanup tells the runtime when the map is
// gone; the runtime then takes the map's value off every key that is still
// there. The cleanup runs on a goroutine of its own while the runtime may be
// running a script, so it only queues the map (weakMapQueue), and the
// runtime releases what is queued on its own goroutine, at the checks a
// running script makes for interrupts (sweepStaleSlots) and at the end of a
// turn. Nothing a script's WeakMap operations touch is shared with another
// goroutine, so they take no lock.
//
// A closed runtime has no turns, so nothing would release the maps that die
// after it closed, and a host that kept one of their keys would keep their
// values too. So closing it releases every map at once (ReleaseClosed), once
// no script is running: one that closed its own runtime runs on to its next
// interrupt check, and must find its WeakMaps as they were until then.
//
// A key's death needs nothing from anyone: its weakMapRefs goes with it, and
// the map's weak reference to it names nothing from then on, which the map
// drops the next time it prunes its keys.
//
// A key's weak reference names its private weakMapRefs record,
// which only the key reaches.
// Releasing a map's object entry needs no lookup on the key. A WeakRef
// or WeakSet referring to that key has its own weak reference to it.
//
// What remains of the gap is the other direction: a value that refers to its
// map keeps the map alive for as long as the key lives, where an ephemeron
// would let the map, and so the value, go once nothing but the value reached
// it. That needs the collector's help.

// weakMap is a WeakMap's internal slot. It has a pointer of its own, so it is
// never made by the tiny allocator, whose blocks a cleanup cannot be attached
// to.
type weakMap struct {
	// state is nil until the first set: a map that never had an entry has
	// nothing to release, and is not given a cleanup.
	state *weakMapState
}

func newWeakMap() *weakMap { return &weakMap{} }

// weakMapState is what releasing a map needs once the map has gone. It is the
// cleanup's argument, so it must not reach the map, and it does not: nothing
// in it refers to the map at all.
type weakMapState struct {
	// id names the map's entries on its keys. The maps' ids are given out in
	// the order the maps are given their first entries, and are never given
	// out again, so a key keeps its entries in the order of their maps' ids,
	// and finds a map's by a search rather than a Go map of its own -- one
	// that every map not yet released, a gone map's included, made larger:
	// a script that makes a WeakMap after another over the same keys left
	// each key a Go map of a hundred and eighty entries, and a set of a new
	// key three times as long as QuickJS's.
	id uint64
	// A deleted entry stays on the key, so reinsertion never tracks
	// the same record twice. Full blocks precede the growing tail.
	keys   []weakKey
	blocks *weakKeys
	active *weakKeys  // backs keys once the tail reaches block capacity
	first  [2]weakKey // initial tail, cleared on growth
	// Prune again at twice the previous survivor count, amortizing
	// the walk over the keys added since.
	pruneAt int
	// pruned is the collector's cycle (gcEpoch) the keys were last pruned
	// in, or the map made in. Only a collection takes keys, so keys are not
	// pruned again until one has run: a map given a thousand keys between
	// two collections had looked at each of them twice, to find none gone.
	pruned  uint32
	nblocks uint32
}

// weakKey is a weak reference to a record, object or symbol, as the address
// of the allocation, which whoever keeps it knows the kind of. It names
// nothing once the target has been collected, and nothing that is ever
// another's: the collector keeps one record for each object a weak
// reference is made to, which goes with the object.
type weakKey struct {
	_ [0]func()
	weak.Pointer[byte]
}

// makeWeakKey is a weak reference to the target whose
// allocation p is.
func makeWeakKey(p unsafe.Pointer) weakKey { return weakKey{Pointer: weak.Make((*byte)(p))} }

// weakMapRefs is a key's values, one for each WeakMap it is a key of. It is
// made the first time the object or symbol becomes a key, and lives as long
// as the key does.
type weakMapRefs struct {
	// first is the entry of the first map, which for most keys is the only
	// one, without more. Its m is nil while it is empty.
	first weakMapFirst
	// more holds the entries of other maps, nil while there are none. It is
	// a pointer, so that a key of one map is given 40 bytes rather than 64.
	more *weakMapMore
	// key is the weak reference to this record, made once, which the maps of its
	// entries keep.
	key weakKey
}

// weakMapFirst is a key's value in its first map, the map named by its
// state, which the entry holds.
type weakMapFirst struct {
	m     *weakMapState
	value Value
}

// weakMapMore is a key's values in the maps other than its first.
type weakMapMore struct {
	// entries are in the order of their maps' ids, so that the entry of the
	// newest map, the one most often given new keys, is added at the end.
	// The entry of a map that has gone stays, its value weakMapGone, until
	// gone says it is as many as the rest: then the entries are compacted,
	// which costs a constant for each that has gone.
	entries []weakMapEntry
	// gone counts the entries of the maps that have gone.
	gone int
}

// weakMapDeleted is the value of a deleted entry. It is no value a script can
// hold, so get never answers with it.
var weakMapDeleted = Value{num: mkTag(KindUninitialized, 2)}

// weakMapGone is the value of an entry in more of a map that has gone.
var weakMapGone = Value{num: mkTag(KindUninitialized, 3)}

// weakMapRefsSlot is the payload of the value an object keeps its
// weakMapRefs in, under its private atomWeakMapRefs property
// (newWeakMapRefs): the record's pointer, in a value of no kind a script
// can hold, which the collector follows as any value's and nothing takes
// for an object. It follows weakMapDeleted's and weakMapGone's.
const weakMapRefsSlot = 4

// weakMapIDs gives the maps their ids. It is the process's rather than a
// runtime's, so that no two maps' entries on a key share an id, whatever
// runtime the key came from.
var weakMapIDs atomic.Uint64

// weakMapEntry is a key's value in one map, the map named by its id.
type weakMapEntry struct {
	id    uint64
	value Value
}

// find is the index in more's entries of the entry of the map with the id,
// or where it would go, and whether it is there. more may be nil.
func (more *weakMapMore) find(id uint64) (int, bool) {
	if more == nil {
		return 0, false
	}
	e := more.entries
	n := len(e)
	if n == 0 || e[n-1].id < id {
		return n, false
	}
	lo, hi := 0, n-1
	for lo < hi {
		m := int(uint(lo+hi) >> 1)
		if e[m].id < id {
			lo = m + 1
		} else {
			hi = m
		}
	}
	return lo, e[lo].id == id
}

// set sets the key's value in the map p, and reports whether the entry is
// new: not there before, not even deleted. q is the registry whose spare
// entries (weakMapRegistry.spare) a key that needs room for more takes, or
// nil.
func (refs *weakMapRefs) set(p *weakMapState, v Value, q *weakMapRegistry) bool {
	if refs.first.m == p {
		refs.first.value = v
		return false
	}
	return refs.setMore(p, v, q)
}

// setMore is set for a key whose entry in p, if any, is not its first.
func (refs *weakMapRefs) setMore(p *weakMapState, v Value, q *weakMapRegistry) bool {
	more := refs.more
	if refs.first.m == nil && more == nil {
		refs.first = weakMapFirst{p, v}
		return true
	}
	i, ok := more.find(p.id)
	if ok {
		e := &more.entries[i]
		gone := e.value.sameBits(weakMapGone)
		if gone {
			more.gone--
		}
		e.value = v
		return gone
	}
	if refs.first.m == nil {
		refs.first = weakMapFirst{p, v}
		return true
	}
	if more == nil {
		more = q.takeSpare()
		refs.more = more
	}
	if more.gone > 0 && 2*more.gone >= len(more.entries) {
		more.compact()
		i, _ = more.find(p.id)
	}
	// slices.Insert, written out: a generic is laid out where no position
	// of the layout lock reaches it, and a map's id is most often past
	// every other's, its entry the last.
	e := append(more.entries, weakMapEntry{p.id, v})
	if i < len(e)-1 {
		copy(e[i+1:], e[i:])
		e[i] = weakMapEntry{p.id, v}
	}
	more.entries = e
	return true
}

// weakRefsOf is the weakMapRefs of a key, made if create is set and there is
// none yet, or nil: for a value that is not an object or a symbol, and for
// one that has never been a key, when create is not set. q is the
// registry an object's holder is taken from, where create is set.
func weakRefsOf(k Value, create bool, q *weakMapRegistry) *weakMapRefs {
	switch {
	case k.IsObject():
		o := k.object()
		// The holder is most often the last property (heldWeakMapRefs).
		if n := int(o.valn) - 1; n >= 0 && o.shape.keys[n].key == atomWeakMapRefs {
			return (*weakMapRefs)(o.valAt(n).ref)
		}
		refs := o.weakMapRefsOf()
		if refs == nil && create {
			refs = o.newWeakMapRefs(q.takeHolder())
		}
		return refs
	case k.IsSymbol():
		s := k.Symbol()
		if s.weakMapRefs == nil && create {
			refs := new(weakMapRefs)
			refs.key = makeWeakKey(unsafe.Pointer(refs))
			s.weakMapRefs = refs
		}
		return s.weakMapRefs
	}
	return nil
}

// set sets the value of the key k, which the caller has checked can be held
// weakly.
func (m *weakMap) set(r *Runtime, k, v Value) { m.setRefs(r, k, v, nil) }

// setRefs is set of a key whose weakMapRefs are refs, or nil if the caller
// has not looked or there are none.
func (m *weakMap) setRefs(r *Runtime, k, v Value, refs *weakMapRefs) {
	s := m.state
	if s == nil {
		s = &weakMapState{id: weakMapIDs.Add(1), pruned: gcEpoch.Load()}
		s.keys = s.first[:0]
		m.state = s
		reg := r.weakMapRegistry()
		reg.live[s] = struct{}{}
		runtime.AddCleanup(m, reportWeakMapDeath, weakMapDeath{reg, s})
	}
	if refs == nil {
		refs = weakRefsOf(k, true, r.weakMaps)
	}
	if refs.set(s, v, r.weakMaps) {
		s.track(refs.key)
	}
}

// get is the key's value in the map p.
// The map's get asks first whether the entry is the key's first, and
// calls this only when it is not, or is deleted.
func (refs *weakMapRefs) get(p *weakMapState) (Value, bool) {
	if refs.first.m == p {
		if v := refs.first.value; !v.sameBits(weakMapDeleted) {
			return v, true
		}
		return Undefined, false
	}
	i, ok := refs.more.find(p.id)
	if !ok {
		return Undefined, false
	}
	v := refs.more.entries[i].value
	if v.sameBits(weakMapDeleted) || v.sameBits(weakMapGone) {
		return Undefined, false
	}
	return v, true
}

// compact takes the entries of the maps that have gone out of more. It
// keeps their room unless they used little of it: the maps a key is given
// entries in between two collections are gone together, and the next
// ones' entries need the room again -- given back each time, a key of a
// WeakMap after another had grown its entries from nothing again after
// every collection. Their room is given back once a collection's entries
// were fewer than a quarter of it.
func (more *weakMapMore) compact() {
	n := len(more.entries)
	e := slices.DeleteFunc(more.entries, func(e weakMapEntry) bool { return e.value.sameBits(weakMapGone) })
	if cap(e) > 4*n {
		e = slices.Clone(e)
	}
	more.entries, more.gone = e, 0
}

// delete marks the key's entry in the map p deleted, and reports whether
// there was one. The entry stays, so that the map need not look the key up
// in its list to forget it, nor add it again if it is set again; it costs
// the key a value's room until the key or the map has gone.
func (refs *weakMapRefs) delete(p *weakMapState) bool {
	v := &refs.first.value
	if refs.first.m != p {
		i, ok := refs.more.find(p.id)
		if !ok {
			return false
		}
		v = &refs.more.entries[i].value
	}
	if v.sameBits(weakMapDeleted) || v.sameBits(weakMapGone) {
		return false
	}
	*v = weakMapDeleted
	return true
}

// remove removes the key's entry in the map p, deleted or not, once the map
// has gone, and reports whether there was one. An entry in more is left
// marked, as gone counts it, and more is dropped once every entry in it
// has gone, to be q's spare if q is not nil.
func (refs *weakMapRefs) remove(p *weakMapState, q *weakMapRegistry) bool {
	if refs.first.m == p {
		refs.first = weakMapFirst{}
		return true
	}
	more := refs.more
	i, ok := more.find(p.id)
	if !ok || more.entries[i].value.sameBits(weakMapGone) {
		return false
	}
	more.entries[i].value = weakMapGone
	if more.gone++; more.gone == len(more.entries) {
		refs.more = nil
		q.keepSpare(more)
	}
	return true
}

// get is the value of the key k, which may be anything. It takes the runtime
// for getOrInsertComputed's sake, as a Map's get does, and does not use it.
func (m *weakMap) get(_ *Runtime, k Value) (Value, bool) {
	if m.state == nil {
		return Undefined, false
	}
	refs := weakRefsOf(k, false, nil)
	if refs == nil {
		return Undefined, false
	}
	if v := refs.first.value; refs.first.m == m.state && !v.sameBits(weakMapDeleted) {
		return v, true
	}
	return refs.get(m.state)
}

// delete removes the key k's entry, and reports whether there was one.
func (m *weakMap) delete(k Value) bool {
	s := m.state
	if s == nil {
		return false
	}
	refs := weakRefsOf(k, false, nil)
	return refs != nil && refs.delete(s)
}

// weakKeyBlock is how many weak references a block of a map's keys holds:
// with the link and the header Go puts before an object of pointers this
// large, a block fills the 2 KB size class.
const weakKeyBlock = 254

// weakKeys is a full block of a map's weak references to its keys'
// records, linked from the state (weakMapState's blocks) as it fills, so
// that the list grows without its references ever being copied.
type weakKeys struct {
	_    [0]func()
	next *weakKeys
	keys [weakKeyBlock]weakKey
}

// tracked is how many weak references the map keeps: its full blocks'
// and the tail's.
func (s *weakMapState) tracked() int { return int(s.nblocks)*weakKeyBlock + len(s.keys) }

// track adds one weak reference to the key's private entries.
func (s *weakMapState) track(k weakKey) {
	if s.tracked() >= s.pruneAt && gcEpoch.Load() != s.pruned {
		s.pruned = gcEpoch.Load()
		s.prune()
		s.pruneAt = max(2*s.tracked(), 8)
	}
	if len(s.keys) == cap(s.keys) {
		s.growKeys()
	}
	s.keys = append(s.keys, k)
}

// growKeys doubles the small tail until it fits a full block.
// A completed block is linked without copying its references.
func (s *weakMapState) growKeys() {
	if s.active != nil {
		s.active.next = s.blocks
		s.blocks = s.active
		s.nblocks++
		s.active = new(weakKeys)
		s.keys = s.active.keys[:0]
		return
	}
	var next []weakKey
	if 2*len(s.keys) >= weakKeyBlock {
		s.active = new(weakKeys)
		next = s.active.keys[:len(s.keys)]
	} else {
		next = make([]weakKey, len(s.keys), max(2*len(s.keys), 2))
	}
	copy(next, s.keys)
	if len(s.keys) == len(s.first) {
		clear(s.first[:])
	}
	s.keys = next
}

// prune packs survivors into the active slice and full blocks. The
// order of the keys does not matter when the map releases them.
func (s *weakMapState) prune() {
	s.keys = pruneWeakKeys(s.keys)
	link := &s.blocks
	for *link != nil {
		b := *link
		live := pruneWeakKeys(b.keys[:])
		need := weakKeyBlock - len(live)
		if need <= len(s.keys) {
			end := len(s.keys) - need
			copy(b.keys[len(live):], s.keys[end:])
			clear(s.keys[end:])
			s.keys = s.keys[:end]
			link = &b.next
		} else {
			s.keys = append(s.keys, live...)
			*link = b.next
			s.nblocks--
		}
	}
}

// pruneWeakKeys is l without the keys that have been collected, in its
// array.
func pruneWeakKeys(l []weakKey) []weakKey {
	kept := l[:0]
	for _, q := range l {
		if q.Value() != nil {
			kept = append(kept, q)
		}
	}
	clear(l[len(kept):])
	return kept
}

// release takes the map's entries off the keys that are left, once the map
// has gone, keeping in q, if it is not nil, what a key's other maps'
// entries were in for the next maps to take.
func (s *weakMapState) release(q *weakMapRegistry) {
	for block := s.blocks; block != nil; block = block.next {
		for _, k := range block.keys[:] {
			s.releaseKey(k, q)
		}
	}
	for _, k := range s.keys {
		s.releaseKey(k, q)
	}
	clear(s.first[:])
	s.nblocks = 0
	s.keys, s.blocks, s.active = nil, nil, nil
}

func (s *weakMapState) releaseKey(k weakKey, q *weakMapRegistry) {
	if p := k.Value(); p != nil {
		(*weakMapRefs)(unsafe.Pointer(p)).remove(s, q)
	}
}

// weakMapRegistry is a runtime's WeakMaps that have entries: those not yet
// released, and those that have gone, from the cleanups that report them,
// until the runtime releases them.
type weakMapRegistry struct {
	// live holds every map's state until the map is released, for a closed
	// runtime to release them all. Only the runtime's goroutine touches it.
	live map[*weakMapState]struct{}

	// pending says that dead has maps in it, for the runtime to ask without
	// taking the lock at every interrupt check.
	pending atomic.Bool
	// mu guards dead, which the cleanup goroutine appends to.
	mu   sync.Mutex
	dead []*weakMapState

	// spare holds the weakMapMore of the keys whose entries in maps other
	// than their first have all been released, emptied, with their room,
	// for a key that needs one to take (setMore) -- until a collection
	// has run since they were kept (spareEpoch), when no key has needed
	// them for a cycle and they go. A script that makes a WeakMap after
	// another over the same keys empties a key's entries at each
	// collection and fills them again before the next: made anew each
	// time, they had been more than half of what the script allocated.
	spare      []*weakMapMore
	spareEpoch uint32

	// holders are the holders of keys' entries made ahead (takeHolder),
	// to be given out last first.
	holders []*weakMapRefs

	// calls is the templates whose register call caches the turn's end
	// lets go (releaseRegCalls): kept here, with the runtime's weak
	// bookkeeping, so that the Runtime's fields, which the interpreter's
	// hot code reads, stay where they are.
	calls regCallKeep
	// turn is what is kept of the caches held only while turns run.
	turn turnKeep
	// idle is what tells the functions that no longer run (idleLook).
	idle idleKeep
}

// takeHolder is a holder for the entries of an object about to be a key
// of its first map, its weak reference made. The collector keeps a span's
// weak references in a list by address, which it searches from the start
// for each one it adds (runtime's specialFindSplicePoint): objects made
// one by one, each made a key at once, are each past every one before, a
// search of all of them. Make holders ahead and give out the last
// made first. Each has its own allocation so it goes with its key.
//
// Stop after the first holder on another page. Otherwise, when a
// batch ends partway through a span, registrations from the next
// batch must walk past all those already made in that span. Go uses
// one 8 KiB heap page per span for this size class. The boundary is
// only a batching hint: a different layout changes no lifetimes.
func (q *weakMapRegistry) takeHolder() *weakMapRefs {
	holders := q.holders
	n := len(holders)
	if n == 0 {
		n = min(max(2*cap(holders), 16), 256)
		if cap(holders) < n {
			holders = make([]*weakMapRefs, n)
		}
		holders = holders[:n]
		const pageSize = 8 << 10
		for i := range holders {
			holders[i] = new(weakMapRefs)
			if i > 0 && uintptr(unsafe.Pointer(holders[i]))/pageSize != uintptr(unsafe.Pointer(holders[i-1]))/pageSize {
				n = i + 1
				holders = holders[:n]
				break
			}
		}
	}
	h := holders[n-1]
	holders[n-1] = nil
	q.holders = holders[:n-1]
	h.key = makeWeakKey(unsafe.Pointer(h))
	return h
}

// keepSpare keeps more, emptied, as a spare, if q is not nil.
func (q *weakMapRegistry) keepSpare(more *weakMapMore) {
	if q == nil {
		return
	}
	q.dropSpares()
	more.entries, more.gone = more.entries[:0], 0
	q.spare = append(q.spare, more)
}

// takeSpare is a spare weakMapMore, or a new one.
func (q *weakMapRegistry) takeSpare() *weakMapMore {
	if q != nil {
		if n := len(q.spare); n > 0 {
			more := q.spare[n-1]
			q.spare[n-1] = nil
			q.spare = q.spare[:n-1]
			return more
		}
	}
	return &weakMapMore{}
}

// dropSpares lets the spares go if a collection has run since they were
// kept.
func (q *weakMapRegistry) dropSpares() {
	if e := gcEpoch.Load(); e != q.spareEpoch {
		clear(q.spare)
		q.spare = q.spare[:0]
		q.spareEpoch = e
	}
}

// weakMapDeath is a map's cleanup argument: its state, and the registry to
// report it to.
type weakMapDeath struct {
	q *weakMapRegistry
	s *weakMapState
}

// reportWeakMapDeath queues a map that has gone. It runs on the cleanup
// goroutine.
func reportWeakMapDeath(d weakMapDeath) {
	d.q.mu.Lock()
	d.q.dead = append(d.q.dead, d.s)
	d.q.pending.Store(true)
	d.q.mu.Unlock()
}

// weakMapRegistry is the runtime's registry of WeakMaps, made when the first
// map is given an entry.
func (r *Runtime) weakMapRegistry() *weakMapRegistry {
	if r.weakMaps == nil {
		// The call caches are let go of at the collector's cycles from
		// now on (releaseRegCallsAtCycle), not at the first look, which
		// had found the cycle the process had counted before as new.
		r.weakMaps = &weakMapRegistry{live: map[*weakMapState]struct{}{}, calls: regCallKeep{epoch: gcEpoch.Load()}}
	}
	return r.weakMaps
}

// releaseDeadWeakMaps takes the values of the maps that have gone off their
// keys. It runs on the runtime's goroutine, where nothing else is touching
// those keys.
//
// It is asked at every interrupt check rather than once a collection: a map
// is reported a little after the collection that found it gone, and the
// sooner its entries leave its keys, the less the keys' other entries are
// slowed by them -- a script that makes a WeakMap after another over the
// same keys leaves each key an entry for every map not yet released.
func (r *Runtime) releaseDeadWeakMaps() {
	turnLeftovers[struct{}](r)
	q := r.weakMaps
	if q == nil || !q.pending.Load() {
		return
	}
	q.mu.Lock()
	dead := q.dead
	q.dead = nil
	q.pending.Store(false)
	q.mu.Unlock()
	q.dropSpares()
	for _, s := range dead {
		s.release(q)
		delete(q.live, s)
	}
}

// releaseAllWeakMaps releases every map, gone or not, for a closed runtime.
// A map released while it lives has no entries left: the runtime runs no
// more scripts to miss them.
func (r *Runtime) releaseAllWeakMaps() {
	q := r.weakMaps
	if q == nil {
		return
	}
	r.releaseDeadWeakMaps()
	for s := range q.live {
		s.release(nil)
	}
	clear(q.live)
	clear(q.spare)
	q.spare = nil
}
