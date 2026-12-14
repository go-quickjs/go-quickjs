package ssa

// carryBindingNumbers replaces a loop's first guarded read of a captured
// number with a double phi when both incoming paths stored that number.
// The stores remain visible to exits and other closures. Each header
// takes at most one more register, and each search is bounded in both
// values and blocks, including empty blocks left by inlining.
func carryBindingNumbers(f *Func, dom *domTree, loops *loopForest) bool {
	changed := false
	for l, id := range loops.header {
		h := f.Blocks[id]
		if loops.irreducible[l] || dom.idom[id] < 0 || len(h.Preds) != 2 {
			continue
		}
		b, i := bindingGuard(h, dom)
		if b == nil {
			continue
		}
		guard := b.Values[i]
		load := guard.Args[0]
		cell := load.Args[0]
		a := storedBindingNumber(h.Preds[0], h, cell, dom)
		if a == nil {
			continue
		}
		z := storedBindingNumber(h.Preds[1], h, cell, dom)
		if z == nil {
			continue
		}
		b.Values = append(b.Values[:i], b.Values[i+1:]...)
		args := f.refsOf(2)
		args[0], args[1] = a, z
		*guard = Value{ID: guard.ID, Op: OpPhi, Type: Float64, Args: args, Block: h, Uses: guard.Uses}
		load.Uses--
		a.Uses++
		z.Uses++
		h.Values = f.appendValue(h.Values, nil)
		copy(h.Values[1:], h.Values[:len(h.Values)-1])
		h.Values[0] = guard
		changed = true
	}
	return changed
}

const bindingSearchLimit = 48

// bindingGuard follows the loop's straight-line entry to a load of a
// statically named binding immediately followed by its number guard.
func bindingGuard(b *Block, dom *domTree) (*Block, int) {
	for left := bindingSearchLimit; left > 0; left-- {
		for i, v := range b.Values {
			left--
			if left <= 0 || !preservesBinding(v.Op) {
				return nil, 0
			}
			if v.Op == OpLoadCell && v.Args[0].Op == OpUpvalueCell && v.Args[0].Aux >= 0 && v.Args[0].Aux <= 2 && i+1 < len(b.Values) {
				if g := b.Values[i+1]; g.Op == OpUnboxF64 && g.Args[0] == v {
					return b, i + 1
				}
			}
		}
		if b.Kind != BlockPlain || len(b.Succs) != 1 {
			break
		}
		next := b.Succs[0]
		if next.LoopHeader || len(next.Preds) != 1 || dom.idom[next.ID] != b.ID {
			break
		}
		b = next
	}
	return nil, 0
}

// storedBindingNumber finds the last write on an incoming path. A write
// to a differently named binding can alias this one, so it ends the walk.
func storedBindingNumber(b, h *Block, cell *Value, dom *domTree) *Value {
	for left := bindingSearchLimit; left > 0 && b != h; left-- {
		for i := len(b.Values) - 1; i >= 0; i-- {
			v := b.Values[i]
			left--
			if left <= 0 {
				return nil
			}
			if v.Op == OpPropWrite && v.Upvalue && len(v.Args) == 2 && v.Args[1].Op == OpBoxF64 {
				dst := v.Args[0]
				if dst.Op == OpUpvalueCell && dst.Aux == cell.Aux && dst.Index == cell.Index && dst.Const.Bits == cell.Const.Bits {
					return v.Args[1].Args[0]
				}
			}
			if !preservesBinding(v.Op) {
				return nil
			}
		}
		if b.LoopHeader || len(b.Preds) != 1 || dom.idom[b.ID] != b.Preds[0].ID {
			break
		}
		b = b.Preds[0]
	}
	return nil
}

// These operations leave every binding alone on their continuing path.
// A poll can exit to the interpreter or debugger. When it resumes this
// code, it has checked the runtime limits without running script.
func preservesBinding(op Op) bool {
	switch op {
	case OpPhi, OpConst, OpConstF64, OpPoll, OpLoadCell, OpUpvalueCell,
		OpBoxF64, OpUnboxF64, OpAddF64, OpSubF64, OpMulF64, OpCmpF64:
		return true
	}
	return false
}
