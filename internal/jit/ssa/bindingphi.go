package ssa

// carryLoopValues carries a tested property or a captured number
// into a loop when both incoming paths establish its value.
// The stores remain visible to exits and other closures. Each header
// takes at most one more register, and each search is bounded in both
// values and blocks, including empty blocks left by inlining.
func carryLoopValues(f *Func, dom *domTree, loops *loopForest) bool {
	changed := false
	for l, id := range loops.header {
		h := f.Blocks[id]
		if loops.irreducible[l] || dom.idom[id] < 0 || len(h.Preds) != 2 {
			continue
		}
		if carryProperty(f, h) {
			changed = true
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

// carryProperty takes the word tested on both ways into a loop in
// place of its first load. The receiver, shape and slot must agree.
// The back edge can poll, but cannot run script and continue here.
func carryProperty(f *Func, h *Block) bool {
	i := 0
	for i < len(h.Values) && h.Values[i].Op == OpPhi {
		i++
	}
	if i+1 >= len(h.Values) {
		return false
	}
	cell, load := h.Values[i], h.Values[i+1]
	if cell.Op != OpPropCell || !checksShape(cell) || load.Op != OpLoadCell || load.Args[0] != cell || load.Aux != 0 {
		return false
	}
	var words [2]*Value
	for j, p := range h.Preds {
		n := len(p.Values)
		if p == h || n < 2 || p.Kind != BlockIf || p.Control != p.Values[n-1] ||
			(p.Control.Op != OpLooseNullish && p.Control.Op != OpStrictNullish) {
			return false
		}
		word := p.Control.Args[0]
		last := p.Values[n-2]
		switch {
		case last.Op == OpPropWrite && last.Args[1] == word:
		case last == word && word.Op == OpLoadCell && word.Aux == 0 && n >= 3 &&
			word.Args[0] == p.Values[n-3] && word.Args[0].Op == OpPropCell:
			last = word.Args[0]
		default:
			return false
		}
		if !checksShape(last) || last.Args[0] != cell.Args[0] || last.Const.Bits != cell.Const.Bits || last.Index != cell.Index {
			return false
		}
		words[j] = word
	}
	for _, p := range h.Preds {
		forwardLoopStore(f, p)
	}
	carryWords(f, h, i, words)
	return true
}

// forwardLoopStore replaces the read at a join by the words its two
// predecessors just stored. Nothing may run between either store and
// the read. Both stores remain, with their guards and write barriers.
func forwardLoopStore(f *Func, b *Block) {
	// carryProperty checked the last operation before the test. If
	// it is a load, it reads a guarded property in the preceding cell.
	if len(b.Values) != 3 || len(b.Preds) != 2 || b.LoopHeader || b.Values[1].Op != OpLoadCell {
		return
	}
	cell := b.Values[0]
	if cell.Uses != 1 {
		return
	}
	var words [2]*Value
	for i, p := range b.Preds {
		if p.Kind != BlockPlain || len(p.Values) == 0 {
			return
		}
		store := p.Values[len(p.Values)-1]
		if store.Op != OpPropWrite || !checksShape(store) || store.Args[0] != cell.Args[0] ||
			store.Const.Bits != cell.Const.Bits || store.Index != cell.Index || store.Args[1].Type != Tagged {
			return
		}
		words[i] = store.Args[1]
	}
	carryWords(f, b, 0, words)
}

// carryWords replaces the first read after a block's phis by one more
// phi. Reuse the load's ID. The ordinary shadow and keep passes see the
// two origins, including a word stored from some other property.
func carryWords(f *Func, h *Block, i int, words [2]*Value) {
	cell, load := h.Values[i], h.Values[i+1]
	args := f.refsOf(2)
	copy(args, words[:])
	for _, v := range args {
		v.Uses++
	}
	cell.Known = true
	cell.Uses--
	*load = Value{ID: load.ID, Op: OpPhi, Type: Tagged, Args: args, Block: h, Uses: load.Uses}
	h.Values[i], h.Values[i+1] = load, cell
}
