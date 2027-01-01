package mir

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Both incoming branches must check the very words the phi receives.
func TestLoopReceiver(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"none", "other word", "other edge", "not fused", "try", "effect", "entry"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			h, out := &ssa.Block{LoopHeader: true}, &ssa.Block{}
			phi := &ssa.Value{Op: ssa.OpPhi, Block: h}
			for i, op := range []ssa.Op{ssa.OpLoadCell, ssa.OpPhi} {
				p := &ssa.Block{Kind: ssa.BlockIf, Succs: []*ssa.Block{out, h}}
				x := &ssa.Value{Op: op, Block: p}
				p.Control = &ssa.Value{ID: i, Op: ssa.OpLooseNullish, Block: p, Args: []*ssa.Value{x}, State: &ssa.FrameState{}}
				h.Preds = append(h.Preds, p)
				phi.Args = append(phi.Args, x)
			}
			keep := &ssa.Value{Op: ssa.OpKeep, Args: []*ssa.Value{phi}}
			word := &ssa.Value{Op: ssa.OpKept, Args: []*ssa.Value{keep, phi}}
			obj := &ssa.Value{Op: ssa.OpObjectOf, ID: 2, Args: []*ssa.Value{word}}
			h.Values = []*ssa.Value{phi, keep, word, obj}
			c := core{fused: []bool{true, true}, useFlags: make([]byte, 3)}
			switch change {
			case "other word":
				phi.Args[1] = phi.Args[0]
			case "other edge":
				h.Preds[0].Succs = []*ssa.Block{h, out}
			case "not fused":
				c.fused[0] = false
			case "try":
				obj.Index = ssa.ObjectOfTry
			case "effect":
				h.Values[1] = &ssa.Value{Op: ssa.OpCall}
			case "entry":
				h.Preds = append(h.Preds, &ssa.Block{})
			}
			c.loopReceiver(h)
			for id, flags := range c.useFlags {
				if got := flags&loopObject != 0; got != (change == "none") {
					t.Errorf("v%d marked %t", id, got)
				}
			}
		})
	}
}
