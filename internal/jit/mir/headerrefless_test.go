package mir

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestHeaderReflessSlots checks that the entries clear the pointer word of
// every slot of the header that holds no pointer (headerReflessInto), each
// layout's: a generator level's generator and cursor and a new.target
// kept alone are number words whose slots' pointer words nothing wrote,
// which had been left holding what the VM's stack held there before.
func TestHeaderReflessSlots(t *testing.T) {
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
			var want []int32
			for s := range c.headerSlots {
				slot, laid, ref := int32(c.keepBase()+c.keeps+s), false, false
				for w, at := range c.header {
					if at == slot {
						laid = true
						ref = ref || abi.LevelWord(w).Ref()
					}
				}
				if laid && !ref {
					want = append(want, slot)
				}
			}
			var buf [abi.NumLevelWords]int32
			got := c.headerReflessInto(&buf)
			if !slices.Equal(got, want) {
				t.Errorf("%s, %+v: refless slots %v, want %v", tc.name, hdr, got, want)
			}
			for _, w := range []abi.LevelWord{abi.LevelGenObject, abi.LevelGenCursor, abi.LevelCallTarget, abi.LevelCallCallee, abi.LevelAwaitJob} {
				if s := c.header[w]; s >= 0 && !slices.Contains(got, s) {
					t.Errorf("%s, %+v: word %d's slot %d not cleared", tc.name, hdr, w, s)
				}
			}
			if s := c.header[abi.LevelNewTarget]; s >= 0 && !f.This && !slices.Contains(got, s) {
				t.Errorf("%s: new.target's slot %d, alone, not cleared", tc.name, s)
			}
		}
	}
}
