package ssa

import "slices"

// threadBooleans moves the test of a boxed boolean at a merge to the
// predecessor that boxed it. The other paths still test their own value
// at the merge, including its guard where they bring an unknown tag.
func threadBooleans(f *Func) bool {
	counted, changed := false, false
	for _, h := range f.Blocks {
		if h.LoopHeader || h.Header != nil || len(h.Values) == 0 || len(h.Preds) != 2 {
			continue
		}
		phi, branch := h.Values[0], h
		if phi.Op != OpPhi {
			continue
		}
		if h.Kind == BlockPlain && len(h.Values) == 1 {
			// The inlined function returned the phi, and its caller tests
			// it in the return's sole successor.
			branch = h.Succs[0]
			if len(branch.Preds) != 1 || branch.LoopHeader || branch.Header != nil || len(branch.Values) != 1 {
				continue
			}
		} else if len(h.Values) != 2 {
			continue
		}
		test := branch.Control
		if branch.Kind != BlockIf || test == nil || test.Op != OpTruth || test.Args[0] != phi || branch.Values[len(branch.Values)-1] != test {
			continue
		}
		yes, no := branch.Succs[0], branch.Succs[1]
		if yes == no || yes.ID <= branch.ID || no.ID <= branch.ID || yes.LoopHeader || no.LoopHeader {
			continue
		}
		for i := range h.Preds {
			p, box := h.Preds[i], phi.Args[i]
			if p.ID >= h.ID {
				continue
			}
			value, known := false, false
			edge := slices.Index(p.Succs, h)
			switch {
			case box.Op == OpConst:
				value, known = truth(box.Const)
			case p.Kind == BlockIf && len(p.Succs) == 2 && p.Succs[0] != p.Succs[1]:
				// The short-circuit edge tests the very operand it
				// brings to the merge.
				v := p.Control
				value, known = edge == 0, v.Op == OpTruth && v.Args[0] == box ||
					box.Op == OpBoxBool && box.Args[0] == v
			}
			if !known && (p.Kind != BlockPlain || box.Op != OpBoxBool) {
				continue
			}
			targets := branch.Succs
			if known {
				t := no
				if value {
					t = yes
				}
				if slices.Contains(p.Succs, t) || slices.Index(p.Succs[edge+1:], h) >= 0 {
					continue
				}
				targets = []*Block{t}
			}
			if !counted {
				recount(f)
				counted = true
			}
			// A use beyond the merge, including a frame state's, would need
			// the merge's definition repaired along the new path.
			uses := 1
			if phi.Uses > uses {
				states := [3]*FrameState{h.State, test.State}
				if branch != h {
					states[2] = branch.State
				}
				for _, state := range states {
					if state != nil {
						for _, a := range state.All() {
							if a == phi {
								uses++
							}
						}
					}
				}
			}
			if phi.Uses != uses || test.Uses != 1 {
				break
			}
			if known {
				p.Succs[edge] = targets[0]
			} else {
				p.Kind, p.Control = BlockIf, box.Args[0]
				p.Control.Uses++
				p.Succs = f.blocksOf(yes, no)
			}
			for _, t := range targets {
				j := slices.Index(t.Preds, branch)
				for _, v := range t.Values {
					if v.Op == OpPhi {
						a := v.Args[j]
						v.Args = f.appendValue(v.Args, a)
						a.Uses++
					}
				}
				t.Preds = f.appendBlock(t.Preds, p)
				t.Backedge = append(t.Backedge, false)
			}
			h.Preds = slices.Delete(h.Preds, i, i+1)
			h.Backedge = slices.Delete(h.Backedge, i, i+1)
			phi.Args = slices.Delete(phi.Args, i, i+1)
			box.Uses--
			changed = true
			break
		}
	}
	return changed
}

// sinkBranchControls moves a single-use branch condition from the end of a
// plain predecessor chain across empty pass-through blocks into its BlockIf
// block so the backend can fuse the comparison with the branch.
func sinkBranchControls(f *Func) {
	counted := false
	for _, b := range f.Blocks {
		if b.Kind != BlockIf || b.Control == nil || len(b.Values) != 0 || b.LoopHeader || b.Header != nil || b.State != nil {
			continue
		}
		v := b.Control
		if v.Block == b || v.Shadow != nil || !fusableBranchOp(v.Op) {
			continue
		}
		cur := b
		var src *Block
		for len(cur.Preds) == 1 && !cur.Backedge[0] {
			p := cur.Preds[0]
			if p.Kind != BlockPlain || p.ID >= cur.ID {
				break
			}
			if p == v.Block {
				src = p
				break
			}
			if len(p.Values) != 0 || p.LoopHeader || p.Header != nil || p.State != nil {
				break
			}
			cur = p
		}
		if src == nil || len(src.Values) == 0 || src.Values[len(src.Values)-1] != v {
			continue
		}
		if !counted {
			recount(f)
			counted = true
		}
		if v.Uses != 1 {
			continue
		}
		src.Values = src.Values[:len(src.Values)-1]
		if v.Op == OpNot && len(src.Values) > 0 {
			if u := v.Args[0]; src.Values[len(src.Values)-1] == u && u.Op != OpPhi && u.Shadow == nil && u.Uses == 1 {
				src.Values = src.Values[:len(src.Values)-1]
				u.Block = b
				b.Values = f.appendValue(b.Values, u)
			}
		}
		v.Block = b
		b.Values = f.appendValue(b.Values, v)
	}
}

func fusableBranchOp(op Op) bool {
	switch op {
	case OpNot, OpTruthF64, OpCmpF64, OpCmpI64, OpCmpI32, OpEqWord, OpStrictNullish, OpCellNone, OpObjectIs, OpTailShallow,
		OpLooseNullish, OpEqTagged, OpTypeIs, OpInstanceOf, OpTruth, OpKeyIs, OpCodeIs:
		return true
	}
	return false
}
