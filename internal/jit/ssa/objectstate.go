package ssa

// objectStatePlan replaces one tagged header slot in the states of a loop.
type objectStatePlan struct {
	slot     int
	old, box *Value
	states   map[*FrameState]*FrameState
}

func (p *objectStatePlan) state(f *Func, s *FrameState) *FrameState {
	if s == nil || p.slot >= s.Len() || s.Slot(p.slot) != p.old {
		return s
	}
	if out := p.states[s]; out != nil {
		return out
	}
	out := f.newState(*s)
	f.openEdit()
	f.setSlot(out, p.slot, p.box)
	p.states[s] = out
	return out
}

// boxLoopObjects lets a state name a checked pointer instead of keeping
// its input's tag live across the loop. Only a guard from outside the
// header can supply its state. An OSR entry past that guard gives the
// header another dominator and keeps its original state.
func boxLoopObjects(f *Func, dom *domTree, loops *loopForest) {
	nl := len(loops.header)
	if nl == 0 {
		return
	}
	outer := f.bools(nl)
	for _, p := range loops.parent {
		if p > 0 {
			outer[p-1] = true
		}
	}
	// Quick check: only innermost non-irreducible loops whose header carries
	// at least one non-load shadowed value can benefit. Mark those header
	// values in a flat bitset so we never allocate maps on the common path.
	nv := f.NumValues()
	inHeader := f.bools(nv)
	anyCand := false
	for l := range nl {
		if outer[l] || loops.irreducible[l] {
			continue
		}
		h := f.Blocks[loops.header[l]]
		if h.Header == nil {
			continue
		}
		for _, x := range h.Header.All() {
			if x != nil && x.Shadow != nil && x.Op != OpLoadSlot {
				inHeader[x.ID] = true
				anyCand = true
			}
		}
	}
	if !anyCand {
		return
	}
	// Single pass over f.Blocks: record each candidate value's last use block
	// and find dominating pointer guards read inside innermost loops.
	lastUse := f.ints(nv)
	for i := range lastUse {
		lastUse[i] = -1
	}
	var guards map[int]map[*Value]*Value
	for _, b := range f.Blocks {
		l := loops.loopOf(b.ID)
		inner := l >= 0 && !outer[l] && !loops.irreducible[l]
		var h *Block
		if inner {
			h = f.Blocks[loops.header[l]]
			if h.Header == nil {
				inner = false
			}
		}
		for _, v := range b.Values {
			isPhi := v.Op == OpPhi
			for _, a := range v.Args {
				if inHeader[a.ID] {
					lastUse[a.ID] = b.ID
				}
				if !inner || isPhi {
					continue
				}
				switch a.Op {
				case OpObjectOf:
					if a.Index == ObjectOfTry {
						continue
					}
				case OpArrayOf, OpIndexedOf:
				default:
					continue
				}
				x := a.Args[0]
				if !inHeader[x.ID] || a.Block == h || !dom.dominates(a.Block, h) {
					continue
				}
				if guards == nil {
					guards = make(map[int]map[*Value]*Value)
				}
				if guards[l] == nil {
					guards[l] = make(map[*Value]*Value)
				}
				guards[l][x] = a
			}
		}
		if b.Control != nil && inHeader[b.Control.ID] {
			lastUse[b.Control.ID] = b.ID
		}
	}
	if len(guards) == 0 {
		return
	}
	var plans map[int]*objectStatePlan
	var boxes map[*Value]*Value
	work := nv + len(f.Blocks)
	// Walk in block order so value and state IDs are deterministic.
	for _, b := range f.Blocks {
		l := loops.loopOf(b.ID)
		if guards[l] == nil {
			continue
		}
		if b.Header != nil && b.ID == int(loops.header[l]) && work > 0 {
			for i, x := range b.Header.All() {
				work--
				if work < 0 {
					break
				}
				g := guards[l][x]
				if g == nil || lastUse[x.ID] >= b.ID {
					continue
				}
				if plans == nil {
					plans = make(map[int]*objectStatePlan)
				}
				box := boxes[g]
				if box == nil {
					if boxes == nil {
						boxes = make(map[*Value]*Value)
					}
					box = f.newValue(g.Block, OpBoxObject, Tagged, x.Shadow, g)
					box.Shadow = x.Shadow
					boxes[g] = box
				}
				// A second pointer extends another root through the loop.
				// Limit the exchange to one slot at this pressure.
				plans[l] = &objectStatePlan{i, x, box, make(map[*FrameState]*FrameState)}
				break
			}
		}
		if p := plans[l]; p != nil {
			b.Header, b.State = p.state(f, b.Header), p.state(f, b.State)
			for _, v := range b.Values {
				v.State = p.state(f, v.State)
			}
		}
	}
	if len(boxes) != 0 {
		old := f.origins.of
		of := f.ints(f.NumValues())
		copy(of, old)
		for i := len(old); i < len(of); i++ {
			of[i] = originAbsent
		}
		for _, box := range boxes {
			of[box.ID] = OriginHeap
		}
		f.origins = OriginMap{of}
	}
}
