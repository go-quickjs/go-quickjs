package ssa

import "fmt"

// The build numbers every slot apart: the function's own, and past them
// those of each callee it inlines and each loop it makes of a built-in's
// call, however many, so that a slot's number names one variable
// throughout the function. The frame has no need of a place for each. Of
// the callees inlined at different calls of one frame no more than one
// runs at a time, and an exit inside one, or a call made from it, describes
// that frame and its callers' alone (FrameState). So a callee's slots lie
// in the frame right past its caller's, or its loop's, where every other
// callee of that caller has its own; the homes of the objects the code does
// not make are past the deepest. The states and the passes go by numbers;
// what the code writes and what it tells Go is at places (Func's SlotAt).

// PlaceSlots has the n slots numbered from from on, the newest numbers
// there are, lie in the frame from place at on. What was said of those
// numbers before, for an inlining refused since, is forgotten; a number
// skipped lies past the one before it.
func (f *Func) PlaceSlots(from, at, n int) {
	if len(f.places) == 0 || from < f.placed {
		f.placed, f.places = from, f.places[:0]
	}
	places := f.places[:min(from-f.placed, len(f.places))]
	for len(places) < from-f.placed {
		places = f.appendPlace(places, places[len(places)-1]+1)
	}
	for i := range n {
		places = f.appendPlace(places, int32(at+i))
	}
	f.places = places
}

// EndSlots says the build numbered n slots: any past them, the homes of
// objects the code does not make (escape.go), are past every other's place.
func (f *Func) EndSlots(n int) {
	f.slotCount = n
	f.PlaceSlots(n, 0, 0)
	end := int32(f.Locals + f.StackSize)
	for _, at := range f.places {
		end = max(end, at+1)
	}
	f.unplaced = n - int(end)
}

// SlotAt is the place in the frame of the slot numbered i, counted as slots
// are: the function's own at their numbers, an inlined callee's, a loop's
// and a home where PlaceSlots and EndSlots put them.
func (f *Func) SlotAt(i int) int {
	if i < f.placed {
		return i
	}
	if at := i - f.placed; at < len(f.places) {
		return int(f.places[at])
	}
	return i - f.unplaced
}

// checkPlaces verifies that s's slots lie in the frame in their numbers'
// order, no two at one place, and that each inlined callee's lie past all
// its caller has: what lets callees that never run at once share a place.
func (f *Func) checkPlaces(s *FrameState) error {
	last := -1
	for i := range s.All() {
		at := f.SlotAt(i)
		if at <= last {
			return fmt.Errorf("slot %d lies at %d, not past the slot before it, at %d", i, at, last)
		}
		last = at
	}
	for in := s.Inline; in != nil; in = in.Parent {
		past := f.Locals + f.StackSize
		if up := in.Parent; up != nil {
			past = f.SlotAt(up.Base) + up.Locals
		}
		if at := f.SlotAt(in.Base); at < past {
			return fmt.Errorf("a callee inlined lies at %d, its caller's slots up to %d", at, past)
		}
	}
	return nil
}

// checkReads verifies that v, where it reads a slot of the frame, reads one
// of the function's own (ownSlot): a load, the constant source of a value a
// slot held (origin.go), or a local's slot read as a cell.
func (f *Func) checkReads(v *Value) error {
	switch v.Op {
	case OpLoadSlot:
		if !f.ownSlot(v.Aux) {
			return fmt.Errorf("%v loads slot %d, none of the function's own", v, v.Aux)
		}
	case OpConstSource:
		if v.Aux >= 0 && !f.ownSlot(v.Aux) {
			return fmt.Errorf("%v is the source of slot %d, none of the function's own", v, v.Aux)
		}
	case OpLocalCell:
		if v.Index < 0 || v.Index >= f.FrameLocals {
			return fmt.Errorf("%v is the cell of slot %d, no local of the function's own", v, v.Index)
		}
	}
	return nil
}

// ownSlot reports whether slot i is one of the function's own, which holds
// what it held at the entry wherever the code reads it: native code writes
// the frame's slots only as it exits, or as it calls from an inlined frame,
// and then those past its own. A slot past them may hold what another
// callee, a loop or an object not made left at its place. So every read of
// a slot -- a load, and an exit's record, a call's or a source that takes a
// reference from where a load found it, its origin -- is of one of the
// function's own (checkReads): only an entry loads slots, the live ones of
// the frame Go enters it with or a handler's (fill, entryLoad), and what
// is in an inlined frame, a loop's or an object's home is read by Go
// alone, from the descriptions.
func (f *Func) ownSlot(i int) bool { return i >= 0 && i < f.Locals+f.StackSize }
