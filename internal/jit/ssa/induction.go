package ssa

import (
	"math"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// inductionSteps makes a loop counter's step that cannot overflow an
// int32 operation that does not exit: the sum or difference intPhis made
// of an int32 phi of a loop's header and a constant (OpAddI32Ov,
// OpSubI32Ov), where the loop's conditions bound the phi so that the step
// stays within the int32s. TurboFan types such a phi from its initial
// value, its increment and the bounds its loop's conditions give
// (Typer::TypeInductionVariablePhi, with LoopVariableOptimizer), and a
// phi of a Signed32 range needs no overflow check; this asks the bounds
// at the step rather than typing the phi. The phi's bound is proven
// either way:
//
//   - at the step: an edge whose condition bounds the phi dominates the
//     step's block -- a loop tested at its header, i < n before i++;
//   - at the header: every value the phi takes is bounded, by a constant
//     or by the condition of the edge it comes in on -- a loop tested at
//     its end, i+1 < n on its back edge and i0 < n on its way in.
//
// A strict bound by any int32 (i < n, i > n) leaves room for a step of
// one; a constant's, for a step that it leaves room for. It reports
// whether it changed any.
func inductionSteps(f *Func, dom *domTree) bool {
	changed := false
	settle := func(s *Value) {
		if s.Op == OpAddI32Ov {
			s.Op = OpAddI32
		} else {
			s.Op = OpSubI32
		}
		s.Aux, s.State = 0, nil
		changed = true
	}
	// A step of a value the conditions dominating it bound, or of a
	// constant: a counter's first turn, peeled or rotated ahead of its
	// loop, 0 + 3.
	for _, b := range f.Blocks {
		for _, s := range b.Values {
			c, ok := constStep(s)
			if !ok {
				continue
			}
			upper := c > 0
			bnd, ok := constBound(s.Args[0])
			if !ok {
				bnd, ok = boundAt(f, dom, s.Args[0], b, nil, upper)
			}
			if ok && (upper && bnd+c <= math.MaxInt32 || !upper && bnd+c >= math.MinInt32) {
				settle(s)
			}
		}
	}
	for _, h := range f.Blocks {
		if !h.LoopHeader {
			continue
		}
		for _, p := range h.Values {
			if p.Op != OpPhi {
				break
			}
			if p.Type != Int32 || len(p.Args) != len(h.Preds) {
				continue
			}
			for i, s := range p.Args {
				if i >= len(h.Backedge) || !h.Backedge[i] {
					continue
				}
				c, ok := counterStep(s, p)
				if !ok {
					continue
				}
				if stepFits(f, dom, h, p, s, c) {
					settle(s)
				}
			}
		}
	}
	return changed
}

// counterStep is s's change to p -- positive for a sum with a positive
// constant or a difference with a negative one -- where s is an int32
// step of p that exits where it overflows.
func counterStep(s, p *Value) (int64, bool) {
	if c, ok := constStep(s); ok && s.Args[0] == p {
		return c, true
	}
	return 0, false
}

// constStep is s's change to its first operand, where s is an int32 step
// by a constant that exits where it overflows.
func constStep(s *Value) (int64, bool) {
	if (s.Op != OpAddI32Ov && s.Op != OpSubI32Ov) || len(s.Args) != 2 || s.Args[1].Op != OpConstI32 {
		return 0, false
	}
	c := int64(int32(uint32(s.Args[1].Const.Bits)))
	if s.Op == OpSubI32Ov {
		c = -c
	}
	return c, c != 0
}

// constBound is v's value where it is an int32 constant, or a guard that
// a constant is one (OpCheckI32 of an integral number of the int32s).
func constBound(v *Value) (int64, bool) {
	switch {
	case v.Op == OpConstI32:
		return int64(int32(uint32(v.Const.Bits))), true
	case v.Op == OpCheckI32 && len(v.Args) == 1 && v.Args[0].Op == OpConstF64:
		x := math.Float64frombits(v.Args[0].Const.Bits)
		if x == math.Trunc(x) && x >= math.MinInt32 && x <= math.MaxInt32 && !(x == 0 && math.Signbit(x)) {
			return int64(x), true
		}
	}
	return 0, false
}

// stepFits reports whether p + c, s, stays within the int32s: p bounded at
// s's block by a condition that dominates it, or at the header by each of
// its values' bounds.
func stepFits(f *Func, dom *domTree, h *Block, p, s *Value, c int64) bool {
	upper := c > 0
	fits := func(b int64) bool {
		if upper {
			return b+c <= math.MaxInt32
		}
		return b+c >= math.MinInt32
	}
	if b, ok := boundAt(f, dom, p, s.Block, nil, upper); ok && fits(b) {
		return true
	}
	// Every value p takes, on its edge into the header: the step itself
	// comes in bounded by the condition of its back edge -- a loop tested
	// at its end -- and p, so bounded, bounds the step that follows.
	all := int64(0)
	for i, a := range p.Args {
		var b int64
		if k, ok := constBound(a); ok {
			b = k
		} else if b, ok = boundAt(f, dom, a, h.Preds[i], h, upper); !ok {
			return false
		}
		if i == 0 || upper && b > all || !upper && b < all {
			all = b
		}
	}
	return fits(all)
}

// boundAt is the bound -- upper or lower -- that the conditions of the
// edges dominating block x (and, where next is set, the edge from x to
// next) give v, found walking up from x: an edge from a block of one
// successor's test to its single-predecessor successor, past blocks of
// many predecessors by their immediate dominators.
func boundAt(f *Func, dom *domTree, v *Value, x, next *Block, upper bool) (int64, bool) {
	for steps := 0; x != nil && steps < 32; steps++ {
		if next != nil && x.Kind == BlockIf && x.Succs[0] != x.Succs[1] {
			if b, ok := edgeBound(x, next == x.Succs[0], v, upper); ok {
				return b, true
			}
		}
		if len(x.Preds) == 1 {
			x, next = x.Preds[0], x
			continue
		}
		// Past a merge, the edges that dominate it are its immediate
		// dominator's.
		id := dom.idom[x.ID]
		if id < 0 || id >= len(f.Blocks) || f.Blocks[id].ID != id {
			return 0, false
		}
		x, next = f.Blocks[id], nil
	}
	return 0, false
}

// sameInt32Number reports whether x is v's number: v itself, its conversion
// to a double, or the double v guards is an int32 (OpCheckI32), which v
// is wherever v is.
func sameInt32Number(x, v *Value) bool {
	return x == v || x.Op == OpI32ToF64 && x.Args[0] == v || v.Op == OpCheckI32 && v.Args[0] == x
}

// edgeBound is the bound the comparison controlling b gives v on b's true
// (taken) or false edge, if it compares v's number: an int32 comparison,
// or one of doubles of v's number, which is no NaN where v is, so that
// its false edge is the opposite comparison's true one.
func edgeBound(b *Block, taken bool, v *Value, upper bool) (int64, bool) {
	cmp := b.Control
	if cmp == nil || len(cmp.Args) != 2 || cmp.Op != OpCmpF64 && (cmp.Op != OpCmpI32 || cmp.Aux&CmpUnsigned != 0) {
		return 0, false
	}
	op := ir.Operator(cmp.Aux & 0xff)
	x, n := cmp.Args[0], cmp.Args[1]
	switch {
	case sameInt32Number(x, v):
	case sameInt32Number(n, v):
		// n op v is v op' n.
		x, n = n, x
		switch op {
		case ir.Lt:
			op = ir.Gt
		case ir.Le:
			op = ir.Ge
		case ir.Gt:
			op = ir.Lt
		case ir.Ge:
			op = ir.Le
		}
	default:
		return 0, false
	}
	if !taken {
		switch op {
		case ir.Lt:
			op = ir.Ge
		case ir.Le:
			op = ir.Gt
		case ir.Gt:
			op = ir.Le
		case ir.Ge:
			op = ir.Lt
		default:
			return 0, false
		}
	}
	k, konst := int64(0), false
	switch n.Op {
	case OpConstI32:
		k, konst = int64(int32(uint32(n.Const.Bits))), true
	case OpConstF64:
		// A double bound counts where it is an int32's.
		d := math.Float64frombits(n.Const.Bits)
		if d != math.Trunc(d) || d < math.MinInt32 || d > math.MaxInt32 {
			return 0, false
		}
		k, konst = int64(d), true
	default:
		if cmp.Op == OpCmpF64 && n.Op != OpI32ToF64 {
			// A double of no int32 bounds nothing an int32 has.
			return 0, false
		}
	}
	switch {
	case upper && op == ir.Lt:
		if konst {
			return k - 1, true
		}
		return math.MaxInt32 - 1, true
	case upper && op == ir.Le && konst:
		return k, true
	case !upper && op == ir.Gt:
		if konst {
			return k + 1, true
		}
		return math.MinInt32 + 1, true
	case !upper && op == ir.Ge && konst:
		return k, true
	case op == ir.Eq && konst:
		return k, true
	}
	return 0, false
}
