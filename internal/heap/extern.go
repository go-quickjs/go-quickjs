package heap

import (
	"cmp"
	"slices"
	"unsafe"
)

// ExternKind classifies external memory attached to an externTable handle so
// retention stats never double-count Go-backed slices against Go's HeapAlloc.
type ExternKind uint8

const (
	ExternGoHeap ExternKind = iota // Go []byte / string (already in Go HeapAlloc)
	ExternNonGo                    // Non-Go OS/external memory (disjoint from Go HeapAlloc)
)

// Payload is implemented by Go-side exotic payloads stored in externTable that
// contain strong JS references, records, or atoms.
type Payload interface {
	TracePayload(v *Visitor)
}

// ExternSlot is one entry in Heap's externTable. It never moves: the object
// that owns it has its address (slotAt). A slot given up has no Data, so that
// native code, which compares the type word, needs to test nothing else.
type ExternSlot struct {
	_      [0]func() // no equality function is made for it
	Data   any
	bytes  uint64
	handle uint32 // its index in the table
	owner  Ref    // or none, of one that functions share (ShareExtern)
	kind   ExternKind
	inUse  bool
}

// externChunk is how many slots are made at once: 10 KB of them, a size Go
// allocates without loss.
const externChunk = 256

// externTable has the Go-owned payloads: a slot each, named by its address
// and by a uint32 handle (1-based; 0 is none).
type externTable struct {
	chunks     []*[externChunk]ExternSlot
	sorted     []*[externChunk]ExternSlot // chunks by address, for owned
	n          uint32                     // the handles given so far, 0 included
	freeList   []uint32
	goBytes    uint64
	nonGoBytes uint64
}

func newExternTable(room int) externTable {
	t := externTable{n: 1} // handle 0 is none
	t.grow(room/externChunk + 1)
	return t
}

// grow adds n chunks.
func (t *externTable) grow(n int) {
	slots := make([]ExternSlot, n*externChunk)
	// They lie one after another, and so go in one place among the others,
	// which are in order already: sorting them all for each chunk had taken
	// near half the time of a host that makes many realms.
	at, _ := t.search(uintptr(unsafe.Pointer(&slots[0])))
	first := len(t.chunks)
	for ; len(slots) != 0; slots = slots[externChunk:] {
		t.chunks = append(t.chunks, (*[externChunk]ExternSlot)(slots))
	}
	t.sorted = slices.Insert(t.sorted, at, t.chunks[first:]...)
}

// search is where the chunk at address at is in sorted, or would be.
func (t *externTable) search(at uintptr) (int, bool) {
	return slices.BinarySearchFunc(t.sorted, at, func(c *[externChunk]ExternSlot, at uintptr) int {
		return cmp.Compare(uintptr(unsafe.Pointer(c)), at)
	})
}

// sort makes sorted of chunks.
func (t *externTable) sort() {
	clear(t.sorted)
	t.sorted = append(t.sorted[:0], t.chunks...)
	slices.SortFunc(t.sorted, func(a, b *[externChunk]ExternSlot) int {
		return cmp.Compare(uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(b)))
	})
}

// trim lets go of the chunks past the last live slot, and returns their bytes.
func (t *externTable) trim() uint64 {
	n := t.n
	for n > 1 && !t.at(n-1).inUse {
		n--
	}
	keep := int(n-1)/externChunk + 1
	if keep == len(t.chunks) {
		return 0
	}
	dead := uint64(len(t.chunks)-keep) * uint64(unsafe.Sizeof(*t.chunks[0]))
	t.n = n
	t.freeList = slices.Clone(slices.DeleteFunc(t.freeList, func(handle uint32) bool { return handle >= n }))
	t.chunks = slices.Clone(t.chunks[:keep])
	t.sort()
	return dead
}

// at is the slot of a handle given, live or not.
func (t *externTable) at(handle uint32) *ExternSlot {
	return &t.chunks[handle/externChunk][handle%externChunk]
}

// slot is the live slot of handle, or nil.
func (t *externTable) slot(handle uint32) *ExternSlot {
	if handle == 0 || handle >= t.n {
		return nil
	}
	if s := t.at(handle); s.inUse {
		return s
	}
	return nil
}

// slotAt is the slot whose address an object's header has at word, or nil
// where it has none.
func slotAt(word *uint64) *ExternSlot {
	if is64Bit == 1 {
		return *(**ExternSlot)(unsafe.Pointer(word))
	}
	at := uintptr(*word)
	return *(**ExternSlot)(unsafe.Pointer(&at))
}

// owned is the live slot at address word whose owner is owner, or nil. The
// word is of memory that may be anything's by now.
func (t *externTable) owned(word uint64, owner Ref) *ExternSlot {
	i, found := t.search(uintptr(word))
	if !found {
		i--
	}
	if i < 0 || uint64(uintptr(word)) != word {
		return nil
	}
	c := t.sorted[i]
	off := uintptr(word) - uintptr(unsafe.Pointer(c))
	if off >= unsafe.Sizeof(*c) || off%unsafe.Sizeof(c[0]) != 0 {
		return nil
	}
	if s := &c[off/unsafe.Sizeof(c[0])]; s.inUse && s.owner == owner {
		return s
	}
	return nil
}

// ExternCount is how many external payloads the heap holds.
func (h *Heap) ExternCount() int { return h.externs.count() }

func (t *externTable) alloc(owner Ref, data any, bytes uint64, kind ExternKind) *ExternSlot {
	var handle uint32
	if n := len(t.freeList); n > 0 {
		handle = t.freeList[n-1]
		t.freeList = t.freeList[:n-1]
	} else {
		handle = t.n
		if int(handle/externChunk) == len(t.chunks) {
			t.grow(1)
		}
		t.n++
	}
	s := t.at(handle)
	// Each field where it lies (FunctionHeader.initYoung).
	s.Data, s.bytes, s.handle, s.owner, s.kind, s.inUse = data, bytes, handle, owner, kind, true
	*t.charged(kind) += bytes
	return s
}

// charged is the count of the bytes of the live payloads of kind.
func (t *externTable) charged(kind ExternKind) *uint64 {
	if kind == ExternGoHeap {
		return &t.goBytes
	}
	return &t.nonGoBytes
}

// each calls fn with every live slot.
func (t *externTable) each(fn func(s *ExternSlot)) {
	for handle := uint32(1); handle < t.n; handle++ {
		if s := t.at(handle); s.inUse {
			fn(s)
		}
	}
}

// EachExtern calls fn with every payload the heap keeps, its owner and what
// it is charged for.
func (h *Heap) EachExtern(fn func(owner Ref, data any, bytes uint64)) {
	h.externs.each(func(s *ExternSlot) { fn(s.owner, s.Data, s.bytes) })
}

func (t *externTable) get(handle uint32) any {
	if s := t.slot(handle); s != nil {
		return s.Data
	}
	return nil
}

// updateBytes makes s's payload newBytes large and returns how much more it
// holds than it did, negative where it holds less.
func (t *externTable) updateBytes(s *ExternSlot, newBytes uint64) (delta int64) {
	delta = int64(newBytes - s.bytes)
	*t.charged(s.kind) += newBytes - s.bytes
	s.bytes = newBytes
	return delta
}

func (t *externTable) release(s *ExternSlot) {
	if !s.inUse {
		return
	}
	*t.charged(s.kind) -= s.bytes
	t.freeList = append(t.freeList, s.handle)
	// Its handle, its kind and its charge are written as it is given again.
	s.Data, s.owner, s.inUse = nil, RefNull, false
}

func (t *externTable) count() int {
	return int(t.n) - 1 - len(t.freeList)
}

// size is the bytes of the table itself.
func (t *externTable) size() int {
	return len(t.chunks) * int(unsafe.Sizeof([externChunk]ExternSlot{}))
}

// externAt is the slot of the payload of its own of the object at ptr, whose
// header is hdr, or nil.
func (h *Heap) externAt(ptr unsafe.Pointer, hdr *Header) *ExternSlot {
	switch {
	case hdr.Flags&FlagHasExtern == 0:
		return nil // none, or its template's
	case hdr.Kind == KindExternString:
		return h.externs.slot((*ExternStringObj)(ptr).Extern)
	}
	return slotAt(&(*ExoticHeader)(ptr).Extern)
}

// A function's Extern lies where an exotic object's does: whoever knows that
// there is one need not ask which of the two has it.
const (
	_ = unsafe.Offsetof(FunctionHeader{}.Extern) - unsafe.Offsetof(ExoticHeader{}.Extern)
	_ = unsafe.Offsetof(ExoticHeader{}.Extern) - unsafe.Offsetof(FunctionHeader{}.Extern)
)

func (h *Heap) externOf(ref Ref, hdr *Header) *ExternSlot {
	return h.externAt(h.cage.ptrAt(ref), hdr)
}

// setExtern makes s the slot of the payload of the object ref, whose header is
// hdr: its address in an object, its handle in a string, which has no room for
// more. Nothing else writes these fields but the allocations and dropExtern.
func (h *Heap) setExtern(ref Ref, hdr *Header, s *ExternSlot) {
	word := uint64(uintptr(unsafe.Pointer(s)))
	ptr := h.cage.ptrAt(ref)
	switch {
	case hdr.Kind.IsExoticKind(), hdr.Kind == KindObject && hdr.Aux16&ObjFlagHasExt != 0:
		(*ExoticHeader)(ptr).Extern = word
	case hdr.Kind == KindFunction:
		(*FunctionHeader)(ptr).Extern = word
	case hdr.Kind == KindExternString:
		(*ExternStringObj)(ptr).Extern = s.handle
	default:
		panic("heap: a payload for an object with no room for one")
	}
	hdr.Flags |= FlagHasExtern
}

// dropExtern gives up the payload of ref, if it has one.
func (h *Heap) dropExtern(ref Ref) {
	hdr := h.Header(ref)
	if hdr.Flags&FlagHasExtern == 0 {
		return
	}
	hdr.Flags &^= FlagHasExtern
	if hdr.Kind == KindExternString {
		str := (*ExternStringObj)(unsafe.Pointer(hdr))
		if s := h.externs.slot(str.Extern); s != nil {
			h.externs.release(s)
		}
		str.Extern = 0
		return
	}
	word := &(*ExoticHeader)(unsafe.Pointer(hdr)).Extern
	s := slotAt(word)
	*word = 0
	h.externs.release(s)
}

// OwnedFuncExtern is the Go payload of the function fn, or nil where fn,
// which nothing need hold, is no live function any more and what its memory has
// now names no payload of fn's. A payload that functions share is given for one
// that died too, while its memory is as it was: the caller has another way to
// tell.
func (h *Heap) OwnedFuncExtern(fn Ref) any {
	if fn == RefNull {
		return nil
	}
	word := h.FunctionHeader(fn).Extern
	s := h.externs.owned(word, fn)
	if s == nil {
		s = h.externs.owned(word, RefNull)
	}
	if s == nil {
		return nil
	}
	return s.Data
}

// ShareExtern makes data, of extBytes of Go's heap, a payload that several
// functions share (AllocClosure), those of one template: the template's record
// traces what it holds, and gives it up with FreeShared as it dies, no function
// of it left.
func (h *Heap) ShareExtern(data any, extBytes uint64) *ExternSlot {
	s := h.externs.alloc(RefNull, data, extBytes, ExternGoHeap)
	h.externGrew(extBytes, true)
	return s
}

// FreeShared gives up the payload of s.
func (h *Heap) FreeShared(s *ExternSlot) { h.externs.release(s) }

// SharesExtern reports whether the payload of the function fn is its
// template's.
func (h *Heap) SharesExtern(fn Ref) bool {
	f := h.FunctionHeader(fn)
	return f.Kind == KindFunction && f.Flags&FlagHasExtern == 0 && f.Extern != 0
}
