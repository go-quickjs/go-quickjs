package ssa

// objectStatePlan replaces one tagged header slot, old, in the states of
// a loop by box.
type objectStatePlan struct {
	loop     int
	slot     int
	old, box *Value
}

// objectStates are boxLoopObjects' plans, by their index, and the copies
// of states they made (made), each made once for each state a plan meets
// and taken wherever the plan meets the state again: at is, by a state's
// ID, the index plus one in made of the copy last made of it.
type objectStates struct {
	at    []int32
	made  []objectStatePair
	plans []objectStatePlan
}

// objectStatePair is a state, old, and the copy, nw, plan made of it.
type objectStatePair struct {
	_       [0]func()
	old, nw *FrameState
	plan    int32
}

// loopGuard is a guard, a, of a loop's header value x, which dominates the
// header; next is the index past the next guard of x's, in another loop,
// plus one.
type loopGuard struct {
	_    [0]func()
	loop int
	x, a *Value
	next int32
}

// guardBox is the box made of guard g's pointer.
type guardBox struct {
	_      [0]func()
	g, box *Value
}

// state is s, or the copy plan p of ost makes of it with p's slot boxed,
// made once for each state p meets.
func (ost *objectStates) state(f *Func, p int, s *FrameState) *FrameState {
	pl := &ost.plans[p]
	if s == nil || pl.slot >= s.Len() || s.Slot(pl.slot) != pl.old {
		return s
	}
	if s.id < len(ost.at) {
		if k := ost.at[s.id]; k != 0 {
			if m := ost.made[k-1]; m.old == s && int(m.plan) == p {
				return m.nw
			}
			// A state another loop's plan met too: rare.
			for _, m := range ost.made {
				if m.old == s && int(m.plan) == p {
					return m.nw
				}
			}
		}
	}
	out := f.newState(*s)
	f.openEdit()
	f.setSlot(out, pl.slot, pl.box)
	ost.made = append(ost.made, objectStatePair{old: s, nw: out, plan: int32(p)})
	if s.id < len(ost.at) {
		ost.at[s.id] = int32(len(ost.made))
	}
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
	var guardsBuf [16]loopGuard
	guards := guardsBuf[:0]
	// The guards of each header value, by its ID: the index past its last
	// one's, plus one, each with the next's (loopGuard's next).
	guardAt := f.int32s(nv)
	hasGuard := f.bools(nl)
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
				hasGuard[l] = true
				found := false
				for k := guardAt[x.ID]; k != 0; k = guards[k-1].next {
					if guards[k-1].loop == l {
						guards[k-1].a = a
						found = true
						break
					}
				}
				if !found {
					guards = append(guards, loopGuard{loop: l, x: x, a: a, next: guardAt[x.ID]})
					guardAt[x.ID] = int32(len(guards))
				}
			}
		}
		if b.Control != nil && inHeader[b.Control.ID] {
			lastUse[b.Control.ID] = b.ID
		}
	}
	if len(guards) == 0 {
		return
	}
	var plansBuf [8]objectStatePlan
	var madeBuf [8]objectStatePair
	ost := objectStates{at: f.int32s(f.nextState), made: madeBuf[:0], plans: plansBuf[:0]}
	// Each loop's plan, by the loop, and each guard's box, by the guard's
	// ID: the index past it, plus one.
	planAt, boxAt := f.int32s(nl), f.int32s(nv)
	var boxesBuf [8]guardBox
	boxes := boxesBuf[:0]
	work := nv + len(f.Blocks)
	// Walk in block order so value and state IDs are deterministic.
	for _, b := range f.Blocks {
		l := loops.loopOf(b.ID)
		if l < 0 || !hasGuard[l] {
			continue
		}
		if b.Header != nil && b.ID == int(loops.header[l]) && work > 0 {
			for i, x := range b.Header.All() {
				work--
				if work < 0 {
					break
				}
				var g *Value
				if x != nil && x.ID < nv {
					for k := guardAt[x.ID]; k != 0; k = guards[k-1].next {
						if guards[k-1].loop == l {
							g = guards[k-1].a
							break
						}
					}
				}
				if g == nil || lastUse[x.ID] >= b.ID {
					continue
				}
				var box *Value
				if k := boxAt[g.ID]; k != 0 {
					box = boxes[k-1].box
				}
				if box == nil {
					box = f.newValue(g.Block, OpBoxObject, Tagged, x.Shadow, g)
					box.Shadow = x.Shadow
					boxes = append(boxes, guardBox{g: g, box: box})
					boxAt[g.ID] = int32(len(boxes))
				}
				// A second pointer extends another root through the loop.
				// Limit the exchange to one slot at this pressure.
				ost.plans = append(ost.plans, objectStatePlan{loop: l, slot: i, old: x, box: box})
				planAt[l] = int32(len(ost.plans))
				break
			}
		}
		if k := planAt[l]; k != 0 {
			p := int(k) - 1
			b.Header, b.State = ost.state(f, p, b.Header), ost.state(f, p, b.State)
			for _, v := range b.Values {
				v.State = ost.state(f, p, v.State)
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
		for _, gb := range boxes {
			of[gb.box.ID] = OriginHeap
		}
		f.origins = OriginMap{of}
	}
}
