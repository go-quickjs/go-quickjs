//go:build quickjs_verify

package ssa

import (
	"strings"
	"testing"
)

// TestCheckCallStates has checkCallStates find what a call's own state reads
// from a cell the callee may write, and from a cell of an object that a cell
// the callee may write holds -- a cursor's iterator, the cursor read from a
// property -- each until keepAcrossStores has kept it; and nothing where the
// call leaves before it runs anything.
func TestCheckCallStates(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		site CallSite
		// held has the value read from the cursor's cell, or else from the
		// property's.
		held bool
		want string
	}{
		{"a cell", CallSite{Go: GoCall}, false, "may write"},
		{"a holder's cell", CallSite{Go: GoCall}, true, "which holds slot 0's"},
		{"a native call's, a holder's cell", CallSite{}, true, "which holds slot 0's"},
		{"a leaf's", CallSite{Go: GoLeaf}, true, ""},
	} {
		f := &Func{ThisSlot: -1}
		blk := f.newBlock(-1)
		read := func(cell *Value) *Value {
			v := f.newValue(blk, OpLoadCell, Tagged, cell)
			v.Shadow = cell
			return v
		}
		prop := f.newValue(blk, OpPropCell, Source)
		prop.Key = 7
		y := read(prop)
		if c.held {
			y = read(f.newValue(blk, OpCursorCell, Source, y))
		}
		st := f.newState(FrameState{n: 1})
		f.setSlot(st, 0, y)
		call := f.newValue(blk, OpCall, Tagged)
		call.IC = &InlineCache{Calls: []*CallSite{&c.site}}
		call.State = st
		found := func() (msg string) {
			defer func() {
				if e := recover(); e != nil {
					msg = e.(string)
				}
			}()
			checkCallStates(f)
			return ""
		}
		if got := found(); !strings.Contains(got, c.want) || got != "" && c.want == "" {
			t.Errorf("%s: found %q, want %q", c.name, got, c.want)
		}
		if kept, _, _ := keepAcrossStores(f); kept != (c.want != "") {
			t.Errorf("%s: kept %v", c.name, kept)
		}
		if got := found(); got != "" {
			t.Errorf("%s: found %q once kept", c.name, got)
		}
	}
}
