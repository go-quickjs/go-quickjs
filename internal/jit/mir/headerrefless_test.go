package mir

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestHeaderLayout checks that layHeader assigns a distinct 8-byte slot to
// every active level header word starting at headerBase, and reports the
// exact slot count in headerSlots.
func TestHeaderLayout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		f    ssa.Func
	}{
		{"plain", ssa.Func{}},
		{"generator", ssa.Func{GenEntry: true}},
		{"new.target", ssa.Func{NewTarget: true}},
		{"derived", ssa.Func{This: true, NewTarget: true}},
		{"all", ssa.Func{Cells: true, Loops: true, FrameArgs: true, GenEntry: true, NewTarget: true}},
	} {
		f := tc.f
		for _, hdr := range []struct{ calls, tails, awaits bool }{{}, {true, true, true}} {
			c := &core{f: &f}
			c.hdrCallTarget, c.hdrCallCallee, c.hdrTailsSelf, c.hdrAwaits = hdr.calls, hdr.calls, hdr.tails, hdr.awaits
			c.layHeader()
			seen := make(map[int32]abi.LevelWord)
			base := int32(c.headerBase())
			for w, at := range c.header {
				if at < 0 {
					continue
				}
				if at < base || at >= base+int32(c.headerSlots) {
					t.Errorf("%s, %+v: word %d at slot %d outside [%d,%d)", tc.name, hdr, w, at, base, base+int32(c.headerSlots))
				}
				if prev, dup := seen[at]; dup {
					t.Errorf("%s, %+v: word %d shares slot %d with word %d", tc.name, hdr, w, at, prev)
				}
				seen[at] = abi.LevelWord(w)
			}
			if len(seen) != c.headerSlots {
				t.Errorf("%s, %+v: laid %d words, headerSlots=%d", tc.name, hdr, len(seen), c.headerSlots)
			}
			if f.This && (c.header[abi.LevelThisNum] < 0 || c.header[abi.LevelInstanceNum] < 0) {
				t.Errorf("%s, %+v: derived LevelThisNum/LevelInstanceNum not assigned", tc.name, hdr)
			}
			if f.NewTarget && c.header[abi.LevelNewTarget] < 0 {
				t.Errorf("%s, %+v: LevelNewTarget not assigned", tc.name, hdr)
			}
		}
	}
}
