package ssa

import "testing"

func TestThreadShortCircuitEdge(t *testing.T) {
	t.Parallel()
	c := newFactsCase(t, 5, [2]int{0, 2}, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 3}, [2]int{2, 4})
	p, q, h, yes, no := c.blocks[0], c.blocks[1], c.blocks[2], c.blocks[3], c.blocks[4]
	x := c.f.newValue(p, OpLoadSlot, Tagged)
	p.Control = c.f.newValue(p, OpTruth, Bool, x)
	p.Kind = BlockIf
	y := c.f.newValue(q, OpLoadSlot, Tagged)
	phi := c.f.newValue(h, OpPhi, Tagged, x, y)
	h.Control = c.f.newValue(h, OpTruth, Bool, phi)
	h.Kind = BlockIf
	if !threadBooleans(c.f) || p.Succs[0] != yes || p.Succs[1] != q || h.Succs[1] != no || len(phi.Args) != 1 || phi.Args[0] != y || len(yes.Preds) != 2 || yes.Preds[1] != p {
		t.Fatal("short-circuit edge did not bypass the repeated truth test")
	}
}

func TestThreadLogicalOr(t *testing.T) {
	t.Parallel()
	f := lowerJS(t, `function f(x,y){ const z=(x<1)||(y>2); if (z) return 3; return 4 }`)
	Optimize(f)
	if err := Check(f); err != nil {
		t.Fatal(err)
	}
	for _, b := range f.Blocks {
		if b.Kind == BlockIf && b.Control.Op == OpTruth && b.Control.Args[0].Op == OpPhi {
			t.Fatalf("logical OR still tests a tagged phi:\n%s", f)
		}
	}
}

// An inlined callee merges its return value in one block. The caller
// branches in the next. A later use outside those blocks needs the phi
// on both paths.
func TestThreadReturnedBoolean(t *testing.T) {
	t.Parallel()
	for _, laterUse := range []bool{false, true} {
		c := newFactsCase(t, 6, [2]int{0, 2}, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 3}, [2]int{3, 4}, [2]int{3, 5})
		p, q, h, branch, yes := c.blocks[0], c.blocks[1], c.blocks[2], c.blocks[3], c.blocks[4]
		x := c.f.newValue(p, OpTruth, Bool, c.f.newValue(p, OpLoadSlot, Tagged))
		left := c.f.newValue(p, OpBoxBool, Tagged, x)
		y := c.f.newValue(q, OpTruth, Bool, c.f.newValue(q, OpLoadSlot, Tagged))
		right := c.f.newValue(q, OpBoxBool, Tagged, y)
		p.Kind, p.Control = BlockIf, x
		phi := c.f.newValue(h, OpPhi, Tagged, left, right)
		branch.Kind, branch.Control = BlockIf, c.f.newValue(branch, OpTruth, Bool, phi)
		if laterUse {
			c.f.newValue(yes, OpCheckInit, None, phi)
		}
		if changed := threadBooleans(c.f); changed == laterUse {
			t.Fatalf("later use %t: threading changed %t", laterUse, changed)
		}
		if !laterUse && (p.Succs[0] != yes || len(yes.Preds) != 2 || yes.Preds[1] != p) {
			t.Fatal("short-circuit edge did not reach the caller's successor")
		}
	}
}
