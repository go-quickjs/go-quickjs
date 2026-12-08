package mir

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// exitInlines writes a state's inlined frames outermost first, the
// innermost of the kind asked, at depths 1, 3 and 50. A description that
// shares takes again the run before it of the same frames and kind, not
// one of another kind, and leaves that run as it was; a call's state,
// which does not share, appends a run of its own.
func TestExitInlines(t *testing.T) {
	t.Parallel()
	for _, depth := range []int{1, 3, 50} {
		var inner *ssa.InlineState
		for i := range depth {
			inner = &ssa.InlineState{Parent: inner, PC: uint32(i), Base: i * 4, Site: i + 2, ThisSlot: -1}
		}
		c := core{exitFrame: &abi.ExitFrame{}, exitInlineLast: -1}
		check := func(kind uint64, share bool) (int, int) {
			t.Helper()
			at, n := c.exitInlines(inner, kind, share)
			if n != depth {
				t.Fatalf("depth %d: %d frames", depth, n)
			}
			for i, in := range c.exitFrame.Inlines[at : at+n] {
				wantKind := uint64(abi.ExitHost)
				if i == depth-1 {
					wantKind = kind
				}
				if in.PC != uint64(i) || in.Base != int64(i*4) || in.Site != int64(i+2) || in.ThisSlot != 0 || in.Kind != wantKind {
					t.Fatalf("depth %d, frame %d: %+v", depth, i, in)
				}
			}
			return at, n
		}
		at, n := check(abi.ExitCalled, true)
		c.exitInlineLast = at
		first := slices.Clone(c.exitFrame.Inlines)
		if got, _ := check(abi.ExitCalled, true); got != at || len(c.exitFrame.Inlines) != n {
			t.Fatal("equal exit frames not shared")
		}
		if got, _ := check(abi.ExitHost, true); got != n {
			t.Fatal("different exit kind shared")
		}
		if !slices.Equal(first, c.exitFrame.Inlines[:n]) {
			t.Fatal("previous exit frames changed")
		}
		// Met again after another run: shared all the same, any of the
		// frame's runs, not only the last one written.
		if l := len(c.exitFrame.Inlines); l != 2*n {
			t.Fatalf("depth %d: %d frames, want %d", depth, l, 2*n)
		}
		if got, _ := check(abi.ExitCalled, true); got != at || len(c.exitFrame.Inlines) != 2*n {
			t.Fatal("an equal run before the last not shared")
		}
		at, _ = check(abi.ExitCalled, false)
		c.exitInlineLast = at
		if got, _ := check(abi.ExitCalled, false); got != at+n {
			t.Fatal("call frames shared")
		}
	}
}
