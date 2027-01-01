package heap

import "math"

// TracedRef names a slot of Heap's tracedRefs table by (slot, gen).
// Unlike HostRoots (which are unconditional GC roots), TracedRefs are traced
// during major GC only when reached by a custom graph walk (e.g. WebAssembly's
// instances, tables, globals, and running calls). During minor GC, slots
// created since the last collection (the "new part") are visited as roots so
// external graphs need no write barrier.
type TracedRef struct {
	Slot uint32
	Gen  uint32
}

type tracedSlot struct {
	val      Value
	gen      uint32
	mark     uint32
	inUse    bool
	isNew    bool
	nextFree uint32
}

type tracedRefTable struct {
	slots        []tracedSlot // slot 0 reserved
	newSlots     []uint32     // slots allocated since last collection
	freeHead     uint32
	liveCount    int
	retiredCount int
	markGen      uint32
	walkGen      uint32 // TracedGen's
	// full is how many slots in use ask for a major collection, which alone
	// frees one: twice what the last left, tracedLeast at least.
	full int
}

// tracedLeast is how many slots are in use before they ask for a collection.
const tracedLeast = 1 << 16

func newTracedRefTable() tracedRefTable {
	return tracedRefTable{
		full:  tracedLeast,
		slots: make([]tracedSlot, 1, 32),
	}
}

// AllocTracedRef allocates a tracedRef slot holding val. The slot is placed in
// the "new part" so the next minor collection visits it as a root.
func (h *Heap) AllocTracedRef(val Value) TracedRef {
	t := &h.tracedRefs
	var idx uint32
	if t.freeHead != 0 {
		idx = t.freeHead
		t.freeHead = t.slots[idx].nextFree
		t.slots[idx].nextFree = 0
	} else {
		idx = uint32(len(t.slots))
		t.slots = append(t.slots, tracedSlot{gen: 1})
	}
	s := &t.slots[idx]
	s.val = val
	s.inUse = true
	s.isNew = true
	s.mark = 0
	if h.steps.on {
		s.mark = t.markGen // alive, and being new, its value handed on
	}
	t.liveCount++
	t.newSlots = append(t.newSlots, idx)
	if t.liveCount >= t.full {
		// Asked again only once the collection has counted them.
		t.full = math.MaxInt
		h.RequestMark()
	}
	return TracedRef{Slot: idx, Gen: s.gen}
}

// ReadTracedRef returns the Value stored in tr if the slot is live and its
// generation matches (catching any missed trace edge deterministically instead
// of reading a wild Ref).
func (h *Heap) ReadTracedRef(tr TracedRef) (Value, bool) {
	t := &h.tracedRefs
	if tr.Slot == 0 || int(tr.Slot) >= len(t.slots) {
		return Undefined, false
	}
	s := &t.slots[tr.Slot]
	if !s.inUse || s.gen != tr.Gen {
		return Undefined, false
	}
	return s.val, true
}

// VisitTracedRef marks a TracedRef slot during a major collection walk and
// visits its stored Value.
func (v *Visitor) VisitTracedRef(tr TracedRef) {
	h := v.h
	t := &h.tracedRefs
	if tr.Slot == 0 || int(tr.Slot) >= len(t.slots) {
		return
	}
	s := &t.slots[tr.Slot]
	if !s.inUse || s.gen != tr.Gen {
		return
	}
	if v.isMajor && v.onVisitRef == nil {
		if s.mark == t.markGen {
			return
		}
		s.mark = t.markGen
	}
	if v.remembered != nil && s.isNew {
		return // a root of the next minor collection's (newSlots)
	}
	v.VisitValue(s.val)
}

// TracedGen numbers the major collection v is of, never 0: a walk of a graph
// that leads to TracedRefs marks with it what it has been at. The last step of a
// mark in steps has a number of its own.
func (v *Visitor) TracedGen() uint32 { return v.h.tracedRefs.walkGen }

// WalksFrom is that a walk of such a graph begins at p, a payload that v visits.
// The graph is written with no word to the collector, so that the last step of a
// mark in steps has it walked again, from every payload a step came to.
func (v *Visitor) WalksFrom(p Payload) {
	if v.stepping {
		v.h.steps.walks = append(v.h.steps.walks, p)
	}
}

func (h *Heap) traceNewTracedRefsMinor(v *Visitor) {
	t := &h.tracedRefs
	for _, idx := range t.newSlots {
		s := &t.slots[idx]
		if s.inUse {
			v.VisitValue(s.val)
		}
	}
}

func (h *Heap) clearNewTracedRefs() {
	t := &h.tracedRefs
	for _, idx := range t.newSlots {
		t.slots[idx].isNew = false
	}
	t.newSlots = t.newSlots[:0]
}

func (h *Heap) beginTracedRefsMajor() {
	t := &h.tracedRefs
	t.markGen++
	if t.markGen == 0 {
		t.markGen = 1
	}
	h.beginWalks()
}

// beginWalks has the walks of graphs that lead to TracedRefs begin anew.
func (h *Heap) beginWalks() {
	t := &h.tracedRefs
	t.walkGen++
	if t.walkGen == 0 {
		t.walkGen = 1
	}
}

func (h *Heap) sweepTracedRefsMajor() {
	t := &h.tracedRefs
	if h.OnTracedSweep != nil && h.poisons() {
		h.OnTracedSweep(func(tr TracedRef) bool {
			if tr.Slot == 0 || int(tr.Slot) >= len(t.slots) {
				return false
			}
			s := &t.slots[tr.Slot]
			return s.inUse && s.gen == tr.Gen && s.mark == t.markGen
		})
	}
	for i := 1; i < len(t.slots); i++ {
		s := &t.slots[i]
		if !s.inUse {
			continue
		}
		s.isNew = false
		if s.mark == t.markGen {
			continue
		}
		s.inUse = false
		s.val = Undefined
		t.liveCount--
		if s.gen == math.MaxUint32 {
			t.retiredCount++
			continue
		}
		s.gen++
		s.nextFree = t.freeHead
		t.freeHead = uint32(i)
	}
	t.newSlots = t.newSlots[:0]
	t.full = max(tracedLeast, 2*t.liveCount)
}

// WeakTable maps arbitrary comparable Go keys to weak heap Refs, automatically
// swept on every minor and major collection registered on a Heap.
type WeakTable[K comparable] struct {
	entries map[K]Ref
}

// NewWeakTable creates a WeakTable registered with h so dead entries are
// removed on every minor and major collection.
func NewWeakTable[K comparable](h *Heap) *WeakTable[K] {
	wt := &WeakTable[K]{entries: make(map[K]Ref)}
	h.RegisterWeakSweeper(func(_ bool, isLive func(Ref) bool) {
		for k, ref := range wt.entries {
			if ref == RefNull || !isLive(ref) {
				delete(wt.entries, k)
			}
		}
	})
	return wt
}

// Get returns the Ref for key if present.
func (wt *WeakTable[K]) Get(key K) (Ref, bool) {
	r, ok := wt.entries[key]
	return r, ok
}

// Set stores a weak mapping from key to ref.
func (wt *WeakTable[K]) Set(key K, ref Ref) {
	wt.entries[key] = ref
}

// Delete removes key from the table.
func (wt *WeakTable[K]) Delete(key K) {
	delete(wt.entries, key)
}

// Len returns the number of currently stored entries.
func (wt *WeakTable[K]) Len() int { return len(wt.entries) }

// RegisterWeakSweeper registers a weak-table sweep callback that each
// collection, minor and major, calls once it knows what lives.
func (h *Heap) RegisterWeakSweeper(fn func(isMajor bool, isLive func(Ref) bool)) {
	h.askTaken()
	if fn != nil {
		h.weakSweepers = append(h.weakSweepers, fn)
	}
}
