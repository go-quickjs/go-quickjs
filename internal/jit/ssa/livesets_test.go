package ssa

import "testing"

// TestRoomChecksAskEveryLiveValue: Go's call for room at a write of one key
// moves every property the object has, so that in code with a join's check,
// which looks at the cells again, a write makes none where a reference read from
// a property of any key, or from an object one holds, is live after it
// (roomChecks) -- of the persistent sets too, whose filter for
// what the write itself writes (storeFilter) leaves such references out.
func TestRoomChecksAskEveryLiveValue(t *testing.T) {
	t.Parallel()
	const written, other = 7, 8
	for _, c := range []struct {
		name string
		// live makes the value live after the write, or nil.
		live func(prop func(key uint32) *Value, elem func(a *Value) *Value) *Value
		room bool
	}{
		{"none live", nil, true},
		{"one of no cell of a table", func(_ func(uint32) *Value, elem func(*Value) *Value) *Value { return elem(nil) }, true},
		{"one read from the written key", func(prop func(uint32) *Value, _ func(*Value) *Value) *Value { return prop(written) }, false},
		{"one read from another key", func(prop func(uint32) *Value, _ func(*Value) *Value) *Value { return prop(other) }, false},
		{"one an object of another key holds", func(prop func(uint32) *Value, elem func(*Value) *Value) *Value { return elem(prop(other)) }, false},
	} {
		for k, name := range []string{"bits", "sets", "bits, no join", "sets, no join"} {
			how, joined := [2]int{liveByBits, liveBySets}[k&1], k < 2
			f := &Func{ThisSlot: -1, joined: joined}
			blk := f.newBlock(-1)
			o := f.newValue(blk, OpFreeze, Tagged)
			load := func(cell *Value) *Value {
				y := f.newValue(blk, OpLoadCell, Tagged, cell)
				y.Shadow = cell
				return y
			}
			prop := func(key uint32) *Value {
				cell := f.newValue(blk, OpPropCell, Source, o)
				cell.Key = key
				return load(cell)
			}
			elem := func(a *Value) *Value {
				if a == nil {
					a = o
				}
				return load(f.newValue(blk, OpElemCell, Source, f.newValue(blk, OpArrayOf, Ptr, a), f.newValue(blk, OpConstF64, Float64)))
			}
			var live *Value
			if c.live != nil {
				live = c.live(prop, elem)
			}
			w := f.newValue(blk, OpPropWrite, None, o, f.newValue(blk, OpConst, Tagged))
			w.Key, w.IC = written, &InlineCache{Add: &PropertyAdd{}}
			if live != nil {
				f.newValue(blk, OpFreeze, None, live)
			}
			l := liveAcrossSets(f, how)
			if len(l.stores) != 1 || l.any(0) != (live != nil) || live != nil && (l.sets != nil) != (how == liveBySets) {
				t.Fatalf("%s, by %s: the stores %v, live after it %v", c.name, name, l.stores, l.among(0, nil))
			}
			storeChecksAt(f, l)
			if want := c.room || !joined; w.RoomCall() != want {
				t.Errorf("%s, by %s: a call for room %v, want %v", c.name, name, w.RoomCall(), want)
			}
		}
	}
}
