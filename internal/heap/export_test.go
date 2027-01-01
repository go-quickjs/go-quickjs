package heap

import (
	"math"
	"os"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// What only the package's own tests read of a heap, or make in one.

// QJS_HEAP_FENCES=1 has every heap of the package's tests fence what it frees.
func init() { fencesDefault = os.Getenv("QJS_HEAP_FENCES") == "1" }

// Every mapping the package's tests make looks whether it is made under a lock.
func init() { gopace.CheckLocks(time.Minute) }

// unfenced skips a test of how much memory a heap keeps, gives back or asks the system
// for, where every heap fences what it frees, and says why. A test of what is alive
// does not ask for it.
func unfenced(t *testing.T, why string) {
	t.Helper()
	if fencesDefault {
		t.Skip("in a heap that fences what it frees " + why)
	}
}

// Owner returns the mappingOwner to pass to runtime.KeepAlive across mapped accesses.
func (h *Heap) Owner() any { return h.cage.owner }

// LiveColor returns the current old-generation mark color.
func (h *Heap) LiveColor() uint8 { return h.liveColor }

// RawArrayBytes returns the byte slice of a RawArray up to ByteCap.
func (h *Heap) RawArrayBytes(ref Ref) []byte {
	hdr := h.RawArrayHeader(ref)
	p := unsafe.Add(h.cage.ptrAt(ref), RawArrayHdrSize)
	return unsafe.Slice((*byte)(p), hdr.ByteCap)
}

// AllocRawArray allocates a zeroed noscan byte array of byteCap bytes.
func (h *Heap) AllocRawArray(byteCap uint32) (Ref, error) {
	ref, err := h.allocRawArray(byteCap)
	if err == nil && byteCap > 0 {
		zeroRegion(unsafe.Add(h.cage.ptrAt(ref), RawArrayHdrSize), uintptr(byteCap))
	}
	return ref, err
}

// GetFuncCapture reads capture Ref slot idx of a script or arrow function.
func (h *Heap) GetFuncCapture(fn Ref, idx uint32) Ref {
	return *(*Ref)(unsafe.Add(h.cage.ptrAt(fn), FunctionHdrSize+uintptr(idx)*CaptureRefSize))
}

// GetFuncArrowThis reads the lexThis/cell Value word of an arrow function.
func (h *Heap) GetFuncArrowThis(fn Ref) Value {
	return *h.FuncArrowThis(fn)
}

// RecordWordVals returns the Value slice stored inside a RecordWord object.
func (h *Heap) RecordWordVals(ref Ref) []Value {
	ptr := h.cage.ptrAt(ref)
	rw := (*RecordWordObj)(ptr)
	if rw.Aux16 == 0 {
		return nil
	}
	return unsafe.Slice((*Value)(unsafe.Add(ptr, RecordWordHdrSize)), rw.Aux16)
}

// AllocSymbol allocates a 16-byte Symbol object referencing atom.
func (h *Heap) AllocSymbol(atom uint32) (Ref, error) {
	ref, err := h.AllocImmix(SymbolSize, KindSymbol)
	if err != nil {
		return RefNull, err
	}
	sym := (*SymbolObj)(h.cage.ptrAt(ref))
	sym.Atom = atom
	sym.Desc = RefNull
	return ref, nil
}

// HoleSummary is how many blocks the heap has with holes, full and free.
func (h *Heap) HoleSummary() HoleStats {
	return HoleStats{
		RecyclableBlocks: len(h.recyclableBlocks),
		FullBlocks:       len(h.fullBlocks),
		FreeBlocks:       len(h.freeBlocks) + h.unmadeBlocks(),
	}
}

// PushValueArray appends val to a ValueArray / PropStore / EphemeronTable
// (incrementing InitLen) and fires the element barrier on the store (or owner
// when store is a PropStore and owner != RefNull).
func (h *Heap) PushValueArray(store Ref, val Value) uint32 {
	va := h.ValueArrayHeader(store)
	idx := va.InitLen
	va.InitLen = idx + 1
	h.StoreElem(store, idx, val)
	return idx
}

// SetFuncCapture stores target into capture Ref slot idx of a script or arrow
// function and runs the object barrier.
func (h *Heap) SetFuncCapture(fn Ref, idx uint16, target Ref) {
	slotPtr := (*Ref)(unsafe.Add(h.cage.ptrAt(fn), FunctionHdrSize+uintptr(idx)*CaptureRefSize))
	h.StoreRef(fn, slotPtr, target)
}

// HoleStats counts a heap's blocks.
type HoleStats struct {
	RecyclableBlocks int
	FullBlocks       int
	FreeBlocks       int
}

// Ref reads the heap Ref stored in this Handle.
func (hdl Handle) Ref(h *Heap) Ref {
	return h.handleVals[hdl.idx].Ref()
}

// Slot returns the slot index held by this cell.
func (c *RootCell) Slot() uint32 { return c.slot }

// Gen returns the generation of this cell.
func (c *RootCell) Gen() uint32 { return c.gen }

// ReadHostRoot reads the Value stored in cell if still live and unreleased.
// Caller must pin the result or use it inside a critical section before
// runtime.KeepAlive(cell).
func (h *Heap) ReadHostRoot(cell *RootCell) (Value, bool) {
	if cell == nil || cell.released.Load() {
		return Undefined, false
	}
	idx := cell.slot
	s := h.hostRoots.at(idx)
	if s == nil || !s.inUse || s.gen != cell.gen {
		return Undefined, false
	}
	return s.val, true
}

// endNext has the slot that is given next be at the end of its generations.
func (t *hostRootTable) endNext() {
	c := t.nextRoom()
	c.slots[c.free-1].gen = math.MaxUint32
}

// HostRootsRetiredCount returns how many host-root slots saturated their
// uint32 generation and were permanently retired.
func (h *Heap) HostRootsRetiredCount() int { return h.hostRoots.retiredCount }

// HighWater returns the current S1 high-water mark.
func (s *ValueStack) HighWater() uint32 { return s.highWater }

// SetTop updates the active stack top, raising highWater if top advances past it.
func (s *ValueStack) SetTop(top uint32) error {
	if top > s.commSlots {
		if err := s.commitTo(top); err != nil {
			return err
		}
	}
	s.top = top
	if top > s.highWater {
		s.highWater = top
	}
	if top > s.HighSeen {
		s.HighSeen = top
	}
	return nil
}

// Slot reads the Value at index idx.
func (s *ValueStack) Slot(idx uint32) Value {
	return *(*Value)(unsafe.Add(s.basePtr, uintptr(idx)*ValueSize))
}

// SetSlot writes v to index idx, committing and raising highWater if needed.
func (s *ValueStack) SetSlot(idx uint32, v Value) error {
	need := idx + 1
	if need > s.commSlots {
		if err := s.commitTo(need); err != nil {
			return err
		}
	}
	*(*Value)(unsafe.Add(s.basePtr, uintptr(idx)*ValueSize)) = v
	if need > s.highWater {
		s.highWater = need
	}
	if need > s.HighSeen {
		s.HighSeen = need
	}
	return nil
}

// WriteCell writes val into an open or closed Cell and runs the object write
// barrier on the Cell (open or not, per spec).
func (h *Heap) WriteCell(cell Ref, val Value) {
	c := h.CellHeader(cell)
	if c.Aux16&CellOpen != 0 {
		*(*Value)(h.cage.ptrAt(Ref(c.Aux32))) = val
	} else {
		c.Value = val
	}
	if val.IsHeapRef() {
		h.ObjectBarrier(cell)
	}
}

// AllocFlatUTF8String allocates a canonical WTF-8 FlatUTF8String in the heap
// (24-byte header with units16 Ref at +16 + byte payload at +24).
func (h *Heap) AllocFlatUTF8String(utf8Bytes []byte, utf16Len uint32, flags uint16) (Ref, error) {
	sz := alignUp64(uint64(FlatUTF8DataOffset)+uint64(len(utf8Bytes)), 8)
	ref, err := h.AllocDynamic(sz, KindFlatUTF8String)
	if err != nil {
		return RefNull, err
	}
	ptr := h.cage.ptrAt(ref)
	sh := (*StringHeader)(ptr)
	sh.Aux16 = flags &^ StrFlagASCII
	sh.Aux32 = 0
	sh.Length = utf16Len
	sh.ByteLen = uint32(len(utf8Bytes))
	*(*Ref)(unsafe.Add(ptr, StringHdrSize)) = RefNull // units16
	if len(utf8Bytes) > 0 {
		copy(unsafe.Slice((*byte)(unsafe.Add(ptr, FlatUTF8DataOffset)), len(utf8Bytes)), utf8Bytes)
	}
	return ref, nil
}

// FloatValue boxes a float64, canonicalizing any NaN to CanonicalNaNBits.
func FloatValue(f float64) Value {
	if f != f {
		return Value(CanonicalNaNBits)
	}
	return Value(math.Float64bits(f))
}

// BoolValue boxes a boolean.
func BoolValue(b bool) Value {
	if b {
		return True
	}
	return False
}

// ShortBigIntValue boxes an int64 in [-2^49, 2^49-1] without allocation.
func ShortBigIntValue(i int64) (Value, bool) {
	if i < shortBigMin || i > shortBigMax {
		return 0, false
	}
	return Value(ShortBigIntBase | (uint64(i) & shortBigMask)), true
}

func StringValue(ref Ref) Value { return RefValue(TagString, ref) }
func CellValue(ref Ref) Value   { return RefValue(TagCell, ref) }

func (v Value) IsUndefined() bool   { return v == Undefined }
func (v Value) IsNull() bool        { return v == Null }
func (v Value) IsBool() bool        { return uint32(uint64(v)>>32) == uint32(TagBool>>32) }
func (v Value) Bool() bool          { return uint64(v)&1 != 0 }
func (v Value) IsCell() bool        { return uint32(uint64(v)>>32) == uint32(TagCell>>32) }
func (v Value) IsReservedNaN() bool { return uint64(v) == TagBase }

func (v Value) Float64() float64 {
	return math.Float64frombits(uint64(v))
}

// ObjGetExtern returns the Go payload attached to obj, or nil.
func (h *Heap) ObjGetExtern(obj Ref) any {
	ptr := h.cage.ptrAt(obj)
	hdr := (*Header)(ptr)
	if hdr.Flags&FlagHasExtern == 0 {
		return nil
	}
	if s := h.externAt(ptr, hdr); s != nil {
		return s.Data
	}
	return nil
}

// cellList is an empty list for n values of a host's that is to drop them: they go into it
// one by one, and it never grows. The last copy of a list may keep values alive for a
// cycle or more after they were dropped, in registers the collector reads as pointers: Go
// copies by the vector registers, up to 128 bytes on 386 and 256 on others, nothing clears
// them, and they are saved where a goroutine is preempted, be it another that the thread
// runs by then.
func cellList(n int) []*RootCell { return make([]*RootCell, 0, n) }
