package ssa

import (
	"testing"

	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// lowerRegProgram is the first function src declares, compiled to register
// code and lowered.
func lowerRegProgram(t *testing.T, src string) *ir.Program {
	t.Helper()
	fn := compiledFunctionForTest(t, src)
	if fn.Reg == nil {
		t.Fatalf("%s: no register code", src)
	}
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

const nestSrc = `function f(x, x0, n, w, a) {
	for (var t = 0; t < n; t++)
		for (var j = 1; j < w - 1; j++)
			for (var i = 1; i < w - 1; i++)
				x[j * w + i] = x0[j * w + i] * a
}`

// Code for a loop of a nest, built from its header, leaves at the header of
// each loop around it: their back edges are exits to the interpreter's
// state at their headers, as a poll's (ir.BudgetExit), and nothing before
// the code's header is built. Its header is reached by its entry and its
// own back edges alone, which makes it the code's outermost loop.
func TestOSRLeavesAtOuterHeaders(t *testing.T) {
	p := lowerRegProgram(t, nestSrc)
	headers := map[int]bool{}
	for pc, in := range p.Code {
		if (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target <= pc {
			headers[int(p.Maps[in.Target].PC)] = true
		}
	}
	if len(headers) != 3 {
		t.Fatalf("%d loops, want 3", len(headers))
	}
	for _, f := range osrBuilds(t, p, nil) {
		at := f.FrameAt
		leaves := 0
		for _, b := range f.Blocks {
			if b.PC < 0 {
				continue
			}
			if rpc := int(p.Maps[b.PC].PC); rpc < at {
				if b.Kind != BlockExit || b.ExitKind != ir.BudgetExit || !headers[int(b.State.PC)] || int(b.State.PC) >= at {
					t.Errorf("code for the loop at r%d: b%d at r%d is built:\n%s", at, b.ID, rpc, f)
				}
				leaves++
			}
			if !b.LoopHeader || int(p.Maps[b.PC].PC) != at {
				continue
			}
			for i, pr := range b.Preds {
				if pr.PC >= 0 && !b.Backedge[i] {
					t.Errorf("code for the loop at r%d: its header b%d is reached from b%d, no back edge:\n%s", at, b.ID, pr.ID, f)
				}
			}
		}
		// The outer loop's code has none to leave; the middle's leaves at
		// the outer's header, the inner's at both.
		want := 0
		for h := range headers {
			if h < at {
				want++
			}
		}
		if leaves != want {
			t.Errorf("code for the loop at r%d leaves at %d headers, want %d:\n%s", at, leaves, want, f)
		}
	}
}
