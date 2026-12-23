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
		{"a push of two", CallSite{Go: GoLeaf, LeafKind: LeafArrayPush}, false, true},
		{"pop", CallSite{Pop: true}, false, true},
		{"a sort's copy", CallSite{Go: GoNewArray, Argc: NewArraySort}, false, true},
		{"a sort's write-back", CallSite{Go: GoNewArray, Argc: NewArraySort | NewArrayFill}, false, true},
		{"a typed sort's write-back", CallSite{Go: GoNewArray, Argc: NewArraySort | NewArrayFill | NewArrayTyped}, false, true},
		{"map's array", CallSite{Go: GoNewArray, Argc: NewArrayRoom}, false, false},
		{"a typed filter's array", CallSite{Go: GoNewArray, Argc: NewArrayTyped | NewArrayFill}, false, false},
		{"a leaf", CallSite{Go: GoLeaf}, false, false},
		{"a WeakMap's set", CallSite{Go: GoLeaf, LeafKind: LeafWeakMapSet}, true, true},
		{"an exec that makes its array again", CallSite{Go: GoLeaf, LeafKind: LeafRegExpExec, Reuse: 1}, true, true},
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
