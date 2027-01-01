package ssa

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// invariantProducts are f's products of two unboxings, a * k of the
// sources below, and whether each is in an innermost loop.
func invariantProducts(f *Func) map[*Value]bool {
	out := map[*Value]bool{}
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op == OpMulF64 && v.Args[0].Op == OpUnboxF64 && v.Args[1].Op == OpUnboxF64 {
				out[v] = false
			}
		}
	}
	loops := loopsOf(f)
	for h, in := range loops {
		innermost := true
		for g := range loops {
			if g != h && in[g] {
				innermost = false
			}
		}
		for v := range out {
			if innermost && in[v.Block] {
				out[v] = true
			}
		}
	}
	return out
}

// An invariant pure value of a loop is computed before it, in its
// header's dominator -- out of an inner loop into the turn of the loop
// around it, whose exits that block does not dominate -- and what it
// computes is the slot IR's; one in a block that does not dominate the
// loop's exits stays, as does each of a loop that calls. So it is of each
// function built with no loop peeled (without ir.Program's Bytes), where
// licm alone takes the value out. Built as it is, its innermost loop
// peeled, the loop's value is the peeled iteration's where that one
// dominates it, found again by the facts' walk's numbering before licm
// runs -- a pure value, across the loop's call too -- and out of the
// innermost loop either way (out); one on one of the turn's paths alone
// stays.
func TestLICM(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 8))
	for _, c := range []struct {
		src          string
		fb           Feedback
		hoisted, out bool
	}{
		{`function f(a, k, n) { var s = 0; a = +a; k = +k; for (var j = 0; j < n; j++) for (var i = 0; i < n; i++) s += a * k + i; return s }`, nil, true, true},
		{`function f(a, k, n) { var s = 0; a = +a; k = +k; for (var i = 0; i < n; i++) s += a * k * i; return s }`, nil, true, true},
		// Computed on one of the turn's paths alone.
		{`function f(a, k, n) { var s = 0; a = +a; k = +k; for (var i = 0; i < n; i++) { if (i & 1) s += a * k } return s }`, nil, false, false},
		// Kept across a call at each turn.
		{`function f(a, k, n, g) { var s = 0; a = +a; k = +k; for (var i = 0; i < n; i++) { g(); s += a * k * i } return s }`, goCallsFeedback{}, false, true},
	} {
		p := lowerRegProgram(t, c.src)
		var f *Func
		for _, peeled := range []bool{false, true} {
			q := *p
			if !peeled {
				q.Bytes = nil
			}
			var err error
			// Peeled where it has no guard for a copy to take out too
			// (PeelAll), as licm runs on a peeled loop's.
			ws := &Workspace{Peel: PeelAll}
			if f, err = BuildIn(ws, &q, c.fb); err != nil {
				t.Fatal(err)
			}
			Optimize(f)
			if err := Check(f); err != nil {
				t.Fatalf("%s: %v\n%s", c.src, err, f)
			}
			in := 0
			for _, inLoop := range invariantProducts(f) {
				if inLoop {
					in++
				}
			}
			if (f.Peel.Loops != 0) != peeled {
				t.Errorf("%s: %d loops peeled; want peeling %v", c.src, f.Peel.Loops, peeled)
			}
			// The conditional product must stay on its path. Its loop
			// may still move the induction variable's constant step.
			if !peeled && (c.hoisted != (in == 0) || c.hoisted && f.Hoisted == 0) ||
				peeled && c.out != (in == 0) || c.fb != nil && f.Hoisted != 0 {
				t.Errorf("%s, peeled %v: %d of a * k in an innermost loop, %d values moved:\n%s", c.src, peeled, in, f.Hoisted, f)
			}
		}
		if c.fb != nil {
			continue
		}
		finished := 0
		for _, e := range f.Entries {
			for trial := 0; trial < 30; trial++ {
				slots := make([]ir.Value, p.Locals+p.StackSize)
				for i := range slots {
					slots[i] = randomValue(r)
				}
				slots[p.ParamBase+2] = ir.Float(float64(r.IntN(5)))
				for _, poll := range []int{0, 1, 3} {
					if compare(t, p, f, e.PC, slots, poll, randomHeap(r)) {
						finished++
					}
				}
			}
		}
		if finished == 0 {
			t.Errorf("%s: no run finished", c.src)
		}
	}
}

// A branch's invariant comparison stays in the loop with its branch, which
// the backend makes one comparison and jump, while the invariant product
// after it is computed before the loop. The peeled iteration has a
// comparison of its own, before the loop.
func TestLICMKeepsABranchsComparison(t *testing.T) {
	src := `function f(a, k, n) { var s = 0; a = +a; k = +k; for (var i = 0; i < n; i++) { if (a < k) s += i; else s -= i; s += a * k } return s }`
	f, err := BuildWith(lowerRegProgram(t, src), nil)
	if err != nil {
		t.Fatal(err)
	}
	Optimize(f)
	if err := Check(f); err != nil {
		t.Fatalf("%v\n%s", err, f)
	}
	loops := loopsOf(f)
	inLoop := func(b *Block) bool {
		for _, in := range loops {
			if in[b] {
				return true
			}
		}
		return false
	}
	conditions := 0
	for _, b := range f.Blocks {
		c := b.Control
		if c != nil && c.Op == OpCmpF64 && c.Args[0].Op == OpUnboxF64 && c.Args[1].Op == OpUnboxF64 && c.Block == b && inLoop(b) {
			conditions++
		}
	}
	if conditions != 1 {
		t.Errorf("%d branches in the loop on a < k computed beside them, not 1:\n%s", conditions, f)
	}
	for v, in := range invariantProducts(f) {
		if in {
			t.Errorf("%v, a * k, left in the loop:\n%s", v, f)
		}
	}
}

// Both the nonzero step and the bound are outside a counted loop. Its
// header can use them from the first turn, with or without a peeled turn.
func TestLICMDoubleConstants(t *testing.T) {
	t.Parallel()
	p := lowerRegProgram(t, `function f(x) { var s = +x; for (var i = 0; i < 1000; i++) s += i * i; return s }`)
	for _, peeled := range []bool{false, true} {
		q := *p
		if !peeled {
			q.Bytes = nil
		}
		f, err := BuildWith(&q, nil)
		if err != nil {
			t.Fatal(err)
		}
		Optimize(f)
		if err := Check(f); err != nil {
			t.Fatal(err)
		}
		loops := loopsOf(f)
		if len(loops) != 1 {
			t.Fatalf("want a counted loop, got %d", len(loops))
		}
		var step, bound bool
		for _, body := range loops {
			for b := range body {
				for _, v := range b.Values {
					for _, a := range v.Args {
						if a.Op != OpConstF64 || body[a.Block] {
							continue
						}
						step = step || a.Const == ir.Float(1) && v.Op == OpAddF64
						bound = bound || a.Const == ir.Float(1000) && v.Op == OpCmpF64
					}
				}
			}
		}
		if !step || !bound {
			t.Errorf("peeled %v: step outside loop %v, bound outside loop %v\n%s", peeled, step, bound, f)
		}
	}
}

// TestHoistCells is a loop, blocks 1 to 4, that uses captured bindings'
// cells: which of them are found before it, in block 0.
func TestHoistCells(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// at is the blocks of the loop's cells, of a binding each, and call
		// a block that calls op, or 0.
		at   []int
		call int
		op   GoOp
		// edges is what the graph has besides the loop: 0 enters it at 1,
		// which leaves it for 5 or goes on to 2, which goes on to 4 by way
		// of 3 or not, and 4 goes back.
		edges [][2]int
		want  int
	}{
		{name: "after the exit's test, at every turn", at: []int{2}, want: 1},
		{name: "in the header", at: []int{1}, want: 1},
		{name: "at some turns", at: []int{3}},
		{name: "more than are kept", at: []int{1, 2, 4}, want: loopCells},
		{name: "a call", at: []int{2}, call: 4, op: GoCall},
		{name: "a scope's end", at: []int{2}, call: 3, op: GoClose},
		{name: "a second way in", at: []int{2}, edges: [][2]int{{0, 6}, {6, 1}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fc := newFactsCase(t, 7, append([][2]int{{0, 1}, {1, 2}, {2, 3}, {2, 4}, {3, 4}, {4, 1}, {1, 5}}, c.edges...)...)
			var cells []*Value
			for i, at := range c.at {
				v := fc.f.newValue(fc.blocks[at], OpUpvalueCell, Source)
				v.Index = i
				cells = append(cells, v)
			}
			if c.call != 0 {
				fc.call(c.call, c.op)
			}
			dom := dominators(fc.f)
			var loops loopForest
			loops.build(fc.f, dom)
			licm(fc.f, dom, &loops)
			moved := 0
			for i, v := range cells {
				if v.Block == fc.blocks[0] {
					moved++
				} else if v.Block != fc.blocks[c.at[i]] {
					t.Errorf("cell %d is in block %d", i, v.Block.ID)
				}
				if !slices.Contains(v.Block.Values, v) {
					t.Errorf("cell %d is not among its block's values", i)
				}
			}
			if moved != c.want || fc.f.Hoisted != c.want {
				t.Errorf("%d cells found before the loop, %d values moved; want %d", moved, fc.f.Hoisted, c.want)
			}
		})
	}
}
