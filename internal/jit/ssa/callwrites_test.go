package ssa

import "testing"

// TestCallsThatWriteCells asks, for each call that writes to or moves cells
// of what it is given and each beside it that does not, whether what was
// read from a property's cell or an element's before the call is to be kept
// for it (storeMay): a call missing from allocOnly's list has native code
// read the pointer of a value from a cell written over.
func TestCallsThatWriteCells(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		site       CallSite
		prop, elem bool
	}{
		{"push", CallSite{Push: true}, false, true},
		{"pop", CallSite{Pop: true}, false, true},
		{"a sort's copy", CallSite{Go: GoNewArray, Argc: NewArraySort}, false, true},
		{"a sort's write-back", CallSite{Go: GoNewArray, Argc: NewArraySort | NewArrayFill}, false, true},
		{"a typed sort's write-back", CallSite{Go: GoNewArray, Argc: NewArraySort | NewArrayFill | NewArrayTyped}, false, true},
		{"map's array", CallSite{Go: GoNewArray, Argc: NewArrayRoom}, false, false},
		{"a typed filter's array", CallSite{Go: GoNewArray, Argc: NewArrayTyped | NewArrayFill}, false, false},
		{"a leaf nothing is said of", CallSite{Go: GoLeaf}, true, true},
		{"a leaf that writes anything", CallSite{Go: GoLeaf, LeafWrites: LeafWritesAny}, true, true},
		{"a leaf that writes elements", CallSite{Go: GoLeaf, LeafWrites: LeafWritesElements}, false, true},
		{"a leaf that writes nothing", CallSite{Go: GoLeaf, LeafWrites: LeafWritesNothing}, false, false},
		{"an exec that makes its array again", CallSite{Go: GoLeaf, LeafKind: LeafRegExpExec, LeafWrites: LeafWritesNothing, Reuse: 1}, true, true},
		{"a deletion", CallSite{Go: GoDelete}, true, true},
		{"a store by a key", CallSite{Go: GoKeyedWrite}, true, true},
		{"a call", CallSite{Go: GoCall}, true, true},
	} {
		f := &Func{ThisSlot: -1}
		blk := f.newBlock(-1)
		prop, elem := f.newValue(blk, OpPropCell, Source), f.newValue(blk, OpElemCell, Source)
		prop.Key = 7
		call := f.newValue(blk, OpCall, Tagged)
		call.IC = &InlineCache{Calls: []*CallSite{&c.site}}
		own := f.newValue(blk, OpCallCell, Source, call)
		a := newAliases(f)
		for _, q := range []struct {
			cell *Value
			name string
			want bool
		}{{prop, "property", c.prop}, {elem, "element", c.elem}, {own, "result", true}} {
			if got := a.storeMay(call, storeKey(call), q.cell); got != q.want {
				t.Errorf("%s: may write a cell of a %s: %v, want %v", c.name, q.name, got, q.want)
			}
		}
	}
}

// TestScopeEndLeavesCells asks which of the cells a value may be read from
// a scope's end's call (GoClose) leaves (storeMay): those of the captured
// locals it closes, by the locals it closes them of (CallSite's Captures),
// directly and through a phi and a keep, and no captured binding's of a
// closure, which keeps it, nor a local's in the frame's slot.
func TestScopeEndLeavesCells(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		site CallSite
		// want is of each captured local's cell, 0 to 2.
		want [3]bool
	}{
		{"from the second on", CallSite{Argc: 4, Captures: []int32{3<<1 | 1, 4<<1 | 1, 9<<1 | 1}}, [3]bool{false, true, true}},
		{"the second", CallSite{Argc: 4, Closes: 5, Captures: []int32{3<<1 | 1, 4<<1 | 1, 9<<1 | 1}}, [3]bool{false, true, false}},
		{"none said", CallSite{Argc: 4, Closes: 5}, [3]bool{true, true, true}},
	} {
		c.site.Go = GoClose
		f := &Func{ThisSlot: -1}
		blk := f.newBlock(-1)
		call := f.newValue(blk, OpCall, Tagged)
		call.IC = &InlineCache{Calls: []*CallSite{&c.site}}
		cell := func(op Op, index, aux int) *Value {
			v := f.newValue(blk, op, Source)
			v.Index, v.Aux = index, aux
			return v
		}
		phi := func(args ...*Value) *Value { return f.newValue(blk, OpPhi, Source, args...) }
		load := f.newValue(blk, OpLoadCell, Tagged)
		load.Shadow = cell(OpUpvalueCell, 1, 1)
		prop := cell(OpPropCell, 0, 0)
		own := f.newValue(blk, OpCallCell, Source, call)
		a := newAliases(f)
		for _, q := range []struct {
			name string
			cell *Value
			want bool
		}{
			{"local 0's cell", cell(OpUpvalueCell, 0, 1), c.want[0]},
			{"local 1's cell", cell(OpUpvalueCell, 1, 1), c.want[1]},
			{"local 2's cell", cell(OpUpvalueCell, 2, 1), c.want[2]},
			{"the code's captured binding", cell(OpUpvalueCell, 1, 0), false},
			{"a constant closure's binding", cell(OpUpvalueCell, 1, 2), false},
			{"a called function's binding", cell(OpUpvalueCell, 1, 3), false},
			{"a local in its slot", cell(OpLocalCell, 1, 0), false},
			{"a property", prop, false},
			{"an element", cell(OpElemCell, 0, 0), false},
			{"a phi of a local's cell", phi(prop, cell(OpUpvalueCell, 1, 1)), true},
			{"a phi of a phi of one", phi(prop, phi(cell(OpUpvalueCell, 1, 1), prop)), true},
			{"a phi of bindings", phi(prop, cell(OpUpvalueCell, 1, 0)), false},
			{"a keep of a local's value", f.newValue(blk, OpKeep, Source, load), true},
			{"the result", own, true},
		} {
			if got := a.storeMay(call, storeKey(call), q.cell); got != q.want {
				t.Errorf("%s: may leave %s: %v, want %v", c.name, q.name, got, q.want)
			}
		}
	}
}
