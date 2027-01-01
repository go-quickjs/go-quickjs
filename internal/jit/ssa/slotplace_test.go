package ssa

import "testing"

// Slots numbered apart lie where PlaceSlots put them, two callees of one
// caller at one place, a callee of the first past it, a refused one's
// numbers taken again; and the numbers past all of them past the deepest.
func TestSlotAt(t *testing.T) {
	t.Parallel()
	f := &Func{Locals: 10, StackSize: 2}
	if got := f.SlotAt(40); got != 40 {
		t.Fatalf("with no callee slot 40 lies at %d", got)
	}
	f.PlaceSlots(12, 12, 5) // a callee
	f.PlaceSlots(17, 17, 9) // one inlined in it, refused
	f.PlaceSlots(17, 17, 3) // another there
	f.PlaceSlots(20, 12, 4) // the caller's second
	f.PlaceSlots(24, 16, 1) // one inlined in that
	f.PlaceSlots(25, 12, 6) // the caller's third, refused
	f.EndSlots(25)
	for _, x := range [][2]int{{0, 0}, {11, 11}, {12, 12}, {16, 16}, {17, 17}, {19, 19}, {20, 12}, {23, 15}, {24, 16}, {25, 20}, {31, 26}} {
		if got := f.SlotAt(x[0]); got != x[1] {
			t.Errorf("slot %d lies at %d, want %d", x[0], got, x[1])
		}
	}
	none := &Func{Locals: 3, StackSize: 1}
	none.EndSlots(4)
	if got := none.SlotAt(6); got != 6 {
		t.Errorf("with no callee a home at 6 lies at %d", got)
	}
}

// A load of a slot of an inlined callee, whose place another callee's slot
// may have, is refused by the checks, and so is a source there; one of the
// function's own is not.
func TestCheckReads(t *testing.T) {
	t.Parallel()
	for _, op := range []Op{OpLoadSlot, OpConstSource} {
		for _, x := range []struct {
			slot int
			ok   bool
		}{{0, true}, {11, true}, {12, false}, {20, false}, {25, false}, {-1, op == OpConstSource}} {
			f := &Func{Locals: 10, StackSize: 2}
			f.PlaceSlots(12, 12, 5)
			f.PlaceSlots(17, 12, 8)
			f.EndSlots(25)
			b := f.newBlock(0)
			b.Kind = BlockExit
			f.newValue(b, op, map[Op]Type{OpLoadSlot: Tagged, OpConstSource: Source}[op]).Aux = x.slot
			b.State = f.newState(FrameState{Site: -1})
			for name, err := range map[string]error{"Check": Check(f), "checkDefined": checkDefined(f)} {
				if (err == nil) != x.ok {
					t.Errorf("%s of a function that reads slot %d (%v): %v", name, x.slot, op, err)
				}
			}
		}
	}
}
