package heap

import "unsafe"

// StackInGo is whether a value stack's memory is of Go's heap, all of it from the first
// (goMemory).
const StackInGo = goMemory

// ValueStack is a reserved, non-swept region of 8-byte Values (used for the
// VM value stack and argStack). On 64-bit it lives inside the compressed cage
// so open Cells can reference stack slots by 32-bit Ref; on 32-bit it is a
// dedicated OS mapping registered in mappingDir.
//
// Invariant S1 (docs/engine-heap-design.md, "The value stack"):
// Before every collection (minor or major), slots in [top, highWater) are
// cleared to Undefined, active slots are traced, highWater is updated to
// max(top, maxFrameWindowEnd), and HighSeen is reset to 0.
type ValueStack struct {
	h         *Heap
	baseRef   Ref
	mem       []byte // full reserved virtual range
	basePtr   unsafe.Pointer
	baseAddr  uintptr
	capSlots  uint32
	commSlots uint32
	commBytes uint64
	top       uint32
	highWater uint32
	HighSeen  uint32 // cached copy for native code; reset to 0 at every GC

	// SyncTop optionally returns the VM's current active stack top and high
	// water right before prepareAndTrace clears stale slots.
	SyncTop func() (top, high uint32)

	// OnSweep optionally notifies the VM of the lowered highWater after
	// prepareAndTrace finishes sweeping stale slots.
	OnSweep func(newHigh uint32)

	// MaxWindowEnd optionally returns the highest end index of any running
	// frame's register window (may exceed top when a caller's registers reach
	// past a callee's frame). If nil, new highWater is top.
	MaxWindowEnd func() uint32

	// TraceActive optionally replaces default [0, top) tracing for stacks with
	// frame maps (optimized native frames).
	TraceActive func(s *ValueStack, v *Visitor)
}

// NewValueStack reserves a ValueStack of up to maxSlots 8-byte Value slots
// (committed by Commit, or as they are needed) and registers it as a GC root on h.
func (h *Heap) NewValueStack(maxSlots uint32) (*ValueStack, error) {
	if maxSlots == 0 {
		maxSlots = 1024
	}
	maxBytes := uint64(maxSlots) * ValueSize
	baseRef, mem, err := h.cage.reserveStackRegion(maxBytes)
	if err != nil {
		return nil, err
	}
	s := &ValueStack{
		h:        h,
		baseRef:  baseRef,
		mem:      mem,
		basePtr:  unsafe.Pointer(unsafe.SliceData(mem)),
		baseAddr: sliceBase(mem),
		capSlots: uint32(uint64(len(mem)) / ValueSize),
	}
	// Commit an initial page so slot 0 is immediately addressable.
	if err := s.commitTo(1); err != nil {
		s.mem, s.basePtr = nil, nil // which Close does not find
		return nil, err
	}
	h.stacks = append(h.stacks, s)
	return s, nil
}

func (s *ValueStack) commitTo(needSlots uint32) error {
	if needSlots <= s.commSlots {
		return nil
	}
	if needSlots > s.capSlots {
		return ErrMemoryLimit
	}
	page := osPageSize
	if page < 4096 {
		page = 4096
	}
	needBytes := alignUp64(uint64(needSlots)*ValueSize, page)
	if needBytes > uint64(len(s.mem)) {
		needBytes = uint64(len(s.mem))
	}
	if err := s.h.cage.commitStackPages(s.mem, s.commBytes, needBytes); err != nil {
		return err
	}
	s.commBytes = needBytes
	s.commSlots = uint32(needBytes / ValueSize)
	return nil
}

// Commit makes the first n slots accessible without raising highWater: the
// system backs a page only as a frame first writes it. A slot nothing has
// written is zero bits, the number +0, which names nothing the collector
// follows; a frame writes its slots before it reads them, since one that
// reuses a returned frame's finds what that left.
func (s *ValueStack) Commit(n uint32) error { return s.commitTo(n) }

// Shrink gives all but the first n slots back to the system, none of them in use or
// written since the last collection, and reports whether it did. Commit has them again.
func (s *ValueStack) Shrink(n uint32) bool {
	page := max(osPageSize, 4096)
	to := alignUp64(uint64(n)*ValueSize, page)
	if goMemory || to >= s.commBytes || max(s.top, s.highWater, s.HighSeen) > n {
		return false
	}
	c := s.h.cage
	if c.hooks.decommit(s.mem[to:s.commBytes]) != nil {
		return false
	}
	c.committedBytes -= s.commBytes - to
	c.stackBytes -= s.commBytes - to
	s.commBytes, s.commSlots = to, uint32(to/ValueSize)
	return true
}

// Top returns the active top of the value stack.
func (s *ValueStack) Top() uint32 { return s.top }

// Cap returns the maximum reserved capacity in Value slots.
func (s *ValueStack) Cap() uint32 { return s.capSlots }

// BasePtr returns the base address of slot 0 of the ValueStack.
func (s *ValueStack) BasePtr() unsafe.Pointer { return s.basePtr }

// Seen reports whether the high water is known to be at to or past it since the
// last collection: RaiseHighWater to there does nothing.
func (s *ValueStack) Seen(to uint32) bool { return to <= s.HighSeen }

// RaiseHighWater advances highWater (and HighSeen) to at least to.
func (s *ValueStack) RaiseHighWater(to uint32) error {
	if to > s.commSlots {
		if err := s.commitTo(to); err != nil {
			return err
		}
	}
	if to > s.highWater {
		s.highWater = to
	}
	if to > s.HighSeen {
		s.HighSeen = to
	}
	return nil
}

// SlotRef returns the compressed Ref of stack slot idx for open Cells.
func (s *ValueStack) SlotRef(idx uint32) Ref {
	return s.h.cage.refOf(s.baseAddr + uintptr(idx)*ValueSize)
}

// prepareAndTrace enforces S1 before marking: clears [top, highWater),
// visits active slots, updates highWater = max(top, maxFrameWindowEnd),
// and resets HighSeen = 0.
func (s *ValueStack) prepareAndTrace(v *Visitor, mutateState bool) {
	if s.SyncTop != nil {
		top, high := s.SyncTop()
		if top > s.commSlots {
			top = s.commSlots
		}
		if high > s.commSlots {
			high = s.commSlots
		}
		s.top = top
		if high > s.highWater {
			s.highWater = high
		}
		if top > s.highWater {
			s.highWater = top
		}
	}
	if mutateState {
		for i := s.top; i < s.highWater; i++ {
			*(*Value)(unsafe.Add(s.basePtr, uintptr(i)*ValueSize)) = Undefined
		}
	}
	if s.TraceActive != nil {
		s.TraceActive(s, v)
	} else {
		for i := uint32(0); i < s.top; i++ {
			v.VisitValue(*(*Value)(unsafe.Add(s.basePtr, uintptr(i)*ValueSize)))
		}
	}
	if mutateState {
		newHigh := s.top
		if s.MaxWindowEnd != nil {
			if winEnd := s.MaxWindowEnd(); winEnd > newHigh {
				newHigh = winEnd
			}
		}
		s.highWater = newHigh
		s.HighSeen = 0
		if s.OnSweep != nil {
			s.OnSweep(newHigh)
		}
	}
}

// --- Open & closed Cell operations (docs/engine-heap-design.md, "Objects, arrays, functions and cells") ---

// AllocOpenCell allocates a 16-byte Cell open on stackSlotRef (a Ref obtained
// from ValueStack.SlotRef). The collector does not trace through an open Cell
// because its stack slot is traced as a stack root.
func (h *Heap) AllocOpenCell(stackSlotRef Ref) (Ref, error) {
	ref, err := h.AllocImmix(CellSize, KindCell)
	if err != nil {
		return RefNull, err
	}
	c := h.CellHeader(ref)
	c.Aux16 = CellOpen
	c.Aux32 = uint32(stackSlotRef)
	c.Value = Undefined
	return ref, nil
}

// ReadCell reads the current Value of an open or closed Cell.
func (h *Heap) ReadCell(cell Ref) Value {
	c := h.CellHeader(cell)
	if c.Aux16&CellOpen != 0 {
		return *(*Value)(h.cage.ptrAt(Ref(c.Aux32)))
	}
	return c.Value
}

// CloseCell closes an open Cell in place: copies the variable from its stack
// slot into CellHeader.Value, redirects Aux32 to cell+8, clears CellOpen, and
// runs the object barrier on the Cell so an old Cell retains a young value
// after its owning stack frame pops (TestHeapClosedCell).
func (h *Heap) CloseCell(cell Ref) {
	c := h.CellHeader(cell)
	if c.Aux16&CellOpen == 0 {
		return
	}
	val := *(*Value)(h.cage.ptrAt(Ref(c.Aux32)))
	c.Value = val
	c.Aux32 = uint32(h.cage.refOf(h.cage.addrOf(cell) + 8))
	c.Aux16 &^= CellOpen
	if val.IsHeapRef() {
		h.ObjectBarrier(cell)
	}
}
