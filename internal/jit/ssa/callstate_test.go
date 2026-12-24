package ssa

import (
	"slices"
	"testing"
)

// TestCallStateLiveAcross asks, for each kind of call, whether what its own
// state alone names after it is live across it (liveAcross): where Go may
// make the call, which leaves the code at the call once the callee has run
// -- a call, a method's, an accessor's, a construction's, native or Go's --
// and not where the code leaves before anything is written, nor a register
// of the call's window that nothing reads past it. Each way of finding it
// is asked.
func TestCallStateLiveAcross(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		site CallSite
		// consumed are the window's registers the call consumes.
		consumed uint64
		leftOut  bool
		// want is of each of the state's slots, 0 to 2.
		want [3]bool
	}{
		{name: "Go's", site: CallSite{Go: GoCall}, want: [3]bool{true, true, true}},
		{name: "a native one", site: CallSite{}, want: [3]bool{true, true, true}},
		{name: "a method's", site: CallSite{Method: true}, want: [3]bool{true, true, true}},
		{name: "a getter's", site: CallSite{Accessor: AccessorGet}, want: [3]bool{true, true, true}},
		{name: "a construction's", site: CallSite{Pool: 1}, want: [3]bool{true, true, true}},
		{name: "a comparison's", site: CallSite{Go: GoCall, Instr: 1}, want: [3]bool{true, true, true}},
		{name: "in a window it consumes a register of", site: CallSite{Go: GoCall, Window: 2}, consumed: 1, want: [3]bool{true, false, true}},
		{name: "a native one in such a window", site: CallSite{Window: 2}, consumed: 1 << 1, want: [3]bool{true, true, false}},
		{name: "its frame left out", site: CallSite{}, leftOut: true},
		{name: "a push", site: CallSite{Push: true}},
		{name: "a pop", site: CallSite{Pop: true}},
		{name: "a literal", site: CallSite{Literal: true}},
		{name: "a built-in's construction", site: CallSite{Alloc: true}},
		{name: "a leaf", site: CallSite{Go: GoLeaf}},
		{name: "a store by a key", site: CallSite{Go: GoKeyedWrite}},
		{name: "a deletion", site: CallSite{Go: GoDelete}},
		{name: "a scope's end", site: CallSite{Go: GoClose}},
		{name: "an instruction on the frame", site: CallSite{Go: GoHost}},
		{name: "an await", site: CallSite{Go: GoAwait}},
	} {
		f := &Func{ThisSlot: -1}
		blk := f.newBlock(-1)
		read := func(key uint32) *Value {
			cell := f.newValue(blk, OpPropCell, Source)
			cell.Key = key
			y := f.newValue(blk, OpLoadCell, Tagged, cell)
			y.Shadow = cell
			return y
		}
		// The state's, and one an operation past the call reads, which is
		// live across every call.
		ys, used := []*Value{read(7), read(8), read(9)}, read(10)
		st := f.newState(FrameState{n: len(ys)})
		for i, y := range ys {
			f.setSlot(st, i, y)
		}
		call := f.newValue(blk, OpCall, Tagged)
		call.IC = &InlineCache{Calls: []*CallSite{&c.site}, Consumed: c.consumed, LeavesFrame: c.leftOut}
		call.State = st
		f.newValue(blk, OpFreeze, None, used)
		var want []*Value
		for i, y := range ys {
			if c.want[i] {
				want = append(want, y)
			}
		}
		want = append(want, used)
		for how, name := range []string{liveByBits: "bits", liveBySets: "sets"} {
			if name == "" {
				continue
			}
			l := liveAcrossSets(f, how)
			if len(l.stores) != 1 || l.stores[0] != call {
				t.Fatalf("%s: stores %v", c.name, l.stores)
			}
			var got []*Value
			for _, k := range l.among(0, nil) {
				got = append(got, l.cands[k])
			}
			slices.SortFunc(got, func(a, b *Value) int { return a.ID - b.ID })
			if !slices.Equal(got, want) {
				t.Errorf("%s, by %s: live across it %v, want %v", c.name, name, got, want)
			}
		}
	}
}

// A state's slots are read by their nodes, of 64 slots each, and a window
// lies where it likes: of 300 slots, those its call consumes, on both sides
// of a node's end, are not live across the call, but one another slot names
// too, and each other one is. An earlier call that consumes none has all of
// them live across it.
func TestCallStateLiveAcrossNodes(t *testing.T) {
	t.Parallel()
	const slots, window = 300, 100
	consumed := func(i int) bool { return i >= window && i < window+64 && i%3 != 0 }
	f := &Func{ThisSlot: -1}
	blk := f.newBlock(-1)
	st := f.newState(FrameState{n: slots})
	var ys, want []*Value
	for i := range slots {
		cell := f.newValue(blk, OpPropCell, Source)
		cell.Key = uint32(i + 1)
		y := f.newValue(blk, OpLoadCell, Tagged, cell)
		y.Shadow = cell
		if i == slots-1 {
			y = ys[window+1]
		}
		ys = append(ys, y)
		f.setSlot(st, i, y)
		if i < slots-1 && (!consumed(i) || i == window+1) {
			want = append(want, y)
		}
	}
	mask := uint64(0)
	for i := range 64 {
		if consumed(window + i) {
			mask |= 1 << i
		}
	}
	for _, m := range []uint64{0, mask} {
		call := f.newValue(blk, OpCall, Tagged)
		call.IC = &InlineCache{Calls: []*CallSite{{Go: GoCall, Window: window + 1}}, Consumed: m}
		call.State = st
	}
	for how, name := range []string{liveByBits: "bits", liveBySets: "sets"} {
		if name == "" {
			continue
		}
		l := liveAcrossSets(f, how)
		if len(l.stores) != 2 {
			t.Fatalf("by %s: stores %v", name, l.stores)
		}
		for i, want := range [][]*Value{ys[:slots-1], want} {
			var got []*Value
			for _, k := range l.among(i, nil) {
				got = append(got, l.cands[k])
			}
			slices.SortFunc(got, func(a, b *Value) int { return a.ID - b.ID })
			if !slices.Equal(got, want) {
				t.Errorf("by %s, call %d: %d values live across it, want %d: %v, want %v", name, i, len(got), len(want), got, want)
			}
		}
	}
}
