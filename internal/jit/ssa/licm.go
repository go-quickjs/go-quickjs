package ssa

import "slices"

// Loop-invariant code motion.
//
// A pure value of a loop -- arithmetic, a conversion or a comparison of
// numbers, int32s, booleans or int64 words, which cannot exit -- whose
// operands are all defined outside the loop, or are a number's constant,
// of which it is given one of its own there, is computed once, before it:
// in its header's immediate dominator, not a preheader made for it, inner
// loops first, so that a value moved out of an inner loop may go on out
// of the one around it, the order of the WebAssembly optimizer's licm. A
// value moves only from a block that dominates every block of the loop
// that leaves it, so that no path out of the loop computes what it would
// not have. A loop that calls keeps its values: one moved out would be
// kept across each call, in a register the call saves or a slot, where
// computing it again costs less. Guards stay where they are, since an exit
// needs the loop's state at its instruction, and so do reads of memory,
// boxes (sinkLoopBoxes sinks them), constants other than up to two nonzero
// doubles per innermost loop, and cells (rematerializeUpvalues
// reads them again near each use), but those a loop's every turn uses
// (hoistCells): the guards and reads of the loop's
// invariants leave it by the peeled iteration's (peel.go), but a loop's
// cursor's guard, which goes onto the edges into the loop (entryGuards). A value moved
// changes no state: it is the same value, defined earlier, and every state
// that names it is after it.
//
// The loops are knownFacts' (facts.go): the forest loops.go builds by
// dominance, before which Optimize's last change to the blocks was made;
// a loop whose header does not dominate all of it -- an entry inside it
// -- and a loop around one, keep their values. The walk is the loops'
// blocks, each value once for each loop around its block it is moved out
// of, and each exit once for each loop it leaves, the exits' common
// dominator found up the dominator tree: linear in the values and in the
// sum over the exits of the loops each leaves, which a nest with exits
// from its innermost loop out of every level makes quadratic in its depth
// (TestJITCompileLinear, Func's LicmSteps).
//
// A branch's condition stays with its branch: the backend makes a branch
// on a comparison one comparison and jump, the comparison of the branch's
// own operands, which a loop's invariant ones are live across the loop
// for anyway. Moved out, the loop would test a boolean kept live across
// it instead, no less work a turn. A branch on a comparison is a node of
// the comparison's operands in the reference's builder too
// (maglev-graph-builder.cc 15910-15920, maglev-ir.cc 7982-7988).

// hoistable reports whether v is pure, of no state, and no reference: a
// value licm may compute before the loop it is in.
func hoistable(v *Value) bool {
	if v.State != nil {
		return false
	}
	switch v.Op {
	case OpAddF64, OpSubF64, OpMulF64, OpDivF64, OpNegF64, OpTruthF64, OpCmpF64,
		OpSqrtF64, OpAbsF64, OpMaxF64, OpMinF64, OpFloorF64, OpCeilF64, OpTruncF64, OpRoundF64, OpSignF64, OpFroundF64,
		OpNot, OpToInt32, OpAndI32, OpOrI32, OpXorI32, OpShlI32, OpSarI32, OpShrU32, OpNotI32, OpMulI32, OpClz32,
		OpAddI32, OpSubI32, OpCmpI32, OpI32ToF64, OpU32ToF64, OpBoolToF64, OpBoolToI32,
		OpAddW, OpSubW, OpMulW, OpAndW, OpOrW, OpXorW, OpShlW, OpShrW, OpSarW, OpZextW, OpSextW:
		return true
	}
	return false
}

// licm moves each loop's invariant pure values before it (the file's
// comment), and counts them in Func's Hoisted, dom f's dominator tree and
// lf its loops. Its tables are by block ID and by loop, from the
// workspace: a compile at run time pays for every pass.
func licm(f *Func, dom *domTree, lf *loopForest) {
	nl := len(lf.header)
	if nl == 0 {
		return
	}
	parent := func(l int) int { return int(lf.parent[l]) - 1 }
	// By loop: whether it or one inside it calls or has an entry inside
	// it, and its exits' nearest common dominator, by block ID, -1 for
	// none yet.
	calls, open, near := f.bools(nl), f.bools(nl), f.ints(nl)
	copy(open, lf.irreducible)
	for l := range near {
		near[l] = -1
	}
	// Each loop's place in a walk of the forest that takes a loop and then
	// the loops inside it, and how many loops that is (pre, size): loop l is
	// k or inside it where its place is among k's. Each loop is after the
	// loops inside it, so the sizes are summed in the loops' order and the
	// places given in the reverse. A walk up the loops around l had been
	// taken for each operand and each exit, the depth's steps each: a nest
	// of d loops d^2 steps a value, d^3 its exits.
	pre, size, next := f.ints(nl), f.ints(nl), f.ints(nl)
	for l := range nl {
		size[l]++
		if p := parent(l); p >= 0 {
			size[p] += size[l]
		}
	}
	top := 0
	for l := nl - 1; l >= 0; l-- {
		if p := parent(l); p >= 0 {
			pre[l], next[p] = next[p], next[p]+size[l]
		} else {
			pre[l], top = top, top+size[l]
		}
		next[l] = pre[l] + 1
	}
	// within reports whether loop l is k or inside it.
	within := func(l, k int) bool {
		f.LicmSteps++
		return l >= 0 && pre[k] <= pre[l] && pre[l] < pre[k]+size[k]
	}
	// Each loop's blocks, those whose innermost loop it is, in the
	// blocks' order: blocks[start[l]:start[l+1]].
	start := f.ints(nl + 1)
	for _, b := range f.Blocks {
		if l := lf.loopOf(b.ID); l >= 0 {
			start[l+1]++
		}
	}
	for l := range nl {
		start[l+1] += start[l]
	}
	blocks, fill := f.blockList(start[nl]), f.ints(nl)
	for _, b := range f.Blocks {
		l := lf.loopOf(b.ID)
		if l < 0 {
			continue
		}
		blocks[start[l]+fill[l]] = b
		fill[l]++
		for _, v := range b.Values {
			if v.Op == OpCall || v.Op == OpMathCall {
				calls[l] = true
			}
		}
		for _, s := range b.Succs {
			// b leaves each loop around it that s is not in: the exits'
			// nearest common dominator, which a block dominates where it
			// dominates them all.
			sl := lf.loopOf(s.ID)
			for k := l; k >= 0 && (sl < 0 || !within(sl, k)); k = parent(k) {
				f.LicmSteps++
				switch {
				case near[k] < 0:
					near[k] = b.ID
				case !open[k]:
					for x := near[k]; ; x = dom.idom[x] {
						f.LicmSteps++
						if x < 0 {
							// Past the entries: the loop is not one the
							// header dominates.
							open[k] = true
							break
						}
						if dom.dominates(f.Blocks[x], b) {
							near[k] = x
							break
						}
					}
				}
			}
		}
	}
	// What a loop inside has, the loop around it has: each loop is after
	// the loops inside it.
	for l := range nl {
		if p := parent(l); p >= 0 {
			calls[p] = calls[p] || calls[l]
			open[p] = open[p] || open[l]
		}
	}
	inLoop := func(b *Block, k int) bool {
		l := lf.loopOf(b.ID)
		return l >= 0 && within(l, k)
	}
	// A branch's condition stays with its branch (the file's comment), and
	// so does what a negation of it negates, which only swaps the
	// branch's targets.
	control := f.bools(f.nextID)
	for _, b := range f.Blocks {
		for c := b.Control; c != nil && c.Type == Bool && !control[c.ID]; c = c.Args[0] {
			control[c.ID] = true
			if c.Op != OpNot {
				break
			}
		}
	}
	var subst []*Value
	for l := range nl {
		up := dom.idom[lf.header[l]]
		if calls[l] || open[l] || up < 0 || near[l] < 0 {
			continue
		}
		target, exits := f.Blocks[up], f.Blocks[near[l]]
		constants := 0
		if size[l] == 1 {
			constants = loopConstantRoom(f.Blocks[lf.header[l]])
		}
		if size[l] == 1 {
			hoistCells(f, dom, f.Blocks[lf.header[l]], target, blocks[start[l]:start[l+1]])
		}
		var hoistedConsts [2]*Value
		nHoisted := 0
		// What moves to target, where the loop around this one has it,
		// that loop's walk meets in target's values, after this one's.
		for _, b := range blocks[start[l]:start[l+1]] {
			if !dom.dominates(b, exits) {
				continue
			}
			keep := b.Values[:0]
			f.LicmSteps += len(b.Values)
			for _, v := range b.Values {
				// Nonzero double constants need a load on amd64. Keep a
				// pair (the step and bound of a counted loop) before the
				// loop, deduplicating equal constants so repeated uses
				// share one register. Hoisting at each level of a deep nest
				// would keep every outer loop's constants live across the
				// inner loops.
				if constants > 0 && v.Op == OpConstF64 && v.Const.Bits != 0 {
					var match *Value
					for i := range nHoisted {
						if hoistedConsts[i].Const.Bits == v.Const.Bits {
							match = hoistedConsts[i]
							break
						}
					}
					if match != nil {
						if subst == nil {
							subst = idTable(f.scr().subst, f.nextID)
							f.scr().subst = subst
						}
						subst[v.ID] = match
						continue
					}
					if nHoisted < constants {
						hoistedConsts[nHoisted] = v
						nHoisted++
						v.Block = target
						target.Values = f.appendValue(target.Values, v)
						f.Hoisted++
						continue
					}
				}
				if hoistable(v) && !control[v.ID] && invariantIn(v, l, inLoop) {
					for i, a := range v.Args {
						if inLoop(a.Block, l) {
							// A constant of the loop's: one of its own
							// before the value.
							c := f.newValue(target, a.Op, a.Type)
							c.Const, c.Aux = a.Const, a.Aux
							v.Args[i] = c
							a.Uses--
							c.Uses++
						}
					}
					v.Block = target
					target.Values = f.appendValue(target.Values, v)
					f.Hoisted++
					continue
				}
				keep = append(keep, v)
			}
			b.Values = keep
		}
	}
	if subst != nil {
		rewriteChain(f, subst, true)
	}
}

// loopCells is how many captured bindings' cells hoistCells finds before an
// innermost loop, each held in a general register through it.
const loopCells = 2

// hoistCells finds the cells of captured bindings (OpUpvalueCell) that an
// innermost loop of no call uses at every turn once, before it, in target,
// the block that dominates its header. A cell is found by three loads, each
// of what the one before read -- the frame's list of cells, the cell, where
// its value is now -- and stays where it is until a call: a scope's end is
// one (GoClose), which closes a cell, and so is what makes one. So a cell
// the loop uses is there before it. The three stood before the store in
// every turn of a loop that sums into a captured variable, whose value the
// loop holds in a register: the processor learns where such a store goes
// only at their end, later than the loads of the next turn, which may have
// to wait for it.
//
// The loop is entered on one edge alone, from target: on another, past
// target, a call may have moved the cell.
func hoistCells(f *Func, dom *domTree, h, target *Block, blocks []*Block) {
	entries := 0
	for k, p := range h.Preds {
		if !backEdge(dom, h, k) {
			entries++
			if p != target {
				return
			}
		}
	}
	if entries != 1 {
		return
	}
	room := loopCells
	for _, b := range blocks {
		if room == 0 {
			return
		}
		every := true
		for k, p := range h.Preds {
			if backEdge(dom, h, k) && !dom.dominates(b, p) {
				every = false
				break
			}
		}
		f.LicmSteps += len(h.Preds)
		if !every {
			continue
		}
		keep := b.Values[:0]
		f.LicmSteps += len(b.Values)
		for _, v := range b.Values {
			if v.Op == OpUpvalueCell && len(v.Args) == 0 && room > 0 {
				room--
				v.Block = target
				target.Values = f.appendValue(target.Values, v)
				f.Hoisted++
				continue
			}
			keep = append(keep, v)
		}
		b.Values = keep
	}
}

// loopConstantRoom leaves room for the floating-point phis already
// carried around the loop. The smaller target has thirteen registers
// for doubles. A constant costs nothing to keep at its original use.
func loopConstantRoom(header *Block) int {
	room := 13
	for _, v := range header.Values {
		if v.Op != OpPhi || room == 0 {
			break
		}
		if v.Type == Float64 {
			room--
		}
	}
	return min(room, 2)
}

// invariantIn reports whether every operand of v is defined outside loop
// l, or is a number's constant, which licm gives the value one of its own
// outside it.
func invariantIn(v *Value, l int, inLoop func(*Block, int) bool) bool {
	for _, a := range v.Args {
		if inLoop(a.Block, l) && !numberConst(a) {
			return false
		}
	}
	return true
}

// numberConst reports whether v is the constant of a double, an int32 or
// an int64 word.
func numberConst(v *Value) bool {
	return v.Op == OpConstF64 || v.Op == OpConstI32 || v.Op == OpConstI64
}

// entryGuards moves each loop's guard of its cursor (OpCursorOf) out of
// the loop, onto every edge into its header from outside it: the block
// before the loop, an entry block for code compiled for the loop or for a
// generator resumed at it. The guard is its step's, the header's first
// value but its phis, so that an exit there resumes the interpreter at the
// step with nothing of the turn done; on an edge into the header, the
// exit is the same with the slots of that edge: each of the header's phis
// in the state is its value on the edge. The cursor is the same value on
// every turn where only the loop's start writes its register: defined
// before the loop, not a phi of the header's, which then dominates the
// loop's every step with a guard on every way in, and the step relies on
// it (mir's iterStep takes the cursor's reference unchecked). A phi
// of the header's of the cursor that every back edge brings back as it
// found it -- a loop entered at its start and by code compiled for it --
// is one of the values the edges in bring, each checked on its edge.
// Where the phi takes another value on a back edge -- an entry inside the
// loop, a generator resumed there -- or an edge in is not the only way
// out of its block, or the state names a value of the loop's but the
// header's phis, the guard stays where it is, checking every turn. A copy of the loop's
// body peeled for it (peel.go) had cost the code a turn's size, which the
// guard on the way in does not.
//
// Each edge finds the cursor's state too, past its guard (OpCursorCell's
// CursorState), a phi of the header's where there are several, and the
// step takes it: from the cursor's value it is a reference to decode and
// two loads, which every turn had waited for before its element's.
func entryGuards(f *Func, dom *domTree, lf *loopForest) {
	for _, hid := range lf.header {
		h := f.Blocks[hid]
		for i, g := range h.Values {
			if g.Op == OpPhi || entryRemade(g) {
				continue
			}
			if g.Op == OpCursorOf && g.State != nil && g.State.Inline == nil {
				entryGuard(f, dom, h, i, g)
			}
			break
		}
	}
}

// cursorStep is the step in h, from h.Values[i] on, of the cursor x that a
// guard has found, or nil.
func cursorStep(h *Block, i int, x *Value) *Value {
	for _, v := range h.Values[i:] {
		if v.Op == OpCall && len(v.Args) == 1 && v.Args[0] == x {
			if s := v.Calls()[0]; s.Step && s.Cursor {
				return v
			}
		}
	}
	return nil
}

// entryRemade reports whether v, of a header before its cursor's guard,
// is one an edge into the header makes again for the guard's state there:
// a box of a number or a boolean, a constant or a pure value (hoistable),
// none of which can exit.
func entryRemade(v *Value) bool {
	if v.State != nil {
		return false
	}
	switch v.Op {
	case OpBoxF64, OpBoxBool, OpConst, OpConstF64, OpConstI32:
		return true
	}
	return hoistable(v)
}

// entryGuard moves g, the cursor's guard at h.Values[i], onto the edges
// into header h from outside its loop, where it can (entryGuards).
func entryGuard(f *Func, dom *domTree, h *Block, i int, g *Value) {
	// The cursor: defined before the loop, or a phi of the header's that
	// every back edge brings back as it found it, of what each edge in
	// brings, which that edge's guard checks.
	x := g.Args[0]
	if x.Block == h {
		if x.Op != OpPhi {
			return
		}
		for k := range h.Preds {
			if backEdge(dom, h, k) && x.Args[k] != x {
				return
			}
		}
	}
	for k, p := range h.Preds {
		if !backEdge(dom, h, k) && (p.Kind != BlockPlain || len(p.Succs) != 1) {
			return
		}
	}
	// The state's values of the header's are its phis and what it makes
	// of them before the guard (entryRemade), which each edge makes again.
	for _, v := range g.State.All() {
		if v != nil && v.Block == h && v.Op != OpPhi && !entryRemade(v) {
			return
		}
	}
	step := cursorStep(h, i, x)
	var states []*Value // by edge, nil for one back
	if step != nil {
		states = make([]*Value, len(h.Preds))
	}
	for k, p := range h.Preds {
		if backEdge(dom, h, k) {
			continue
		}
		// at is v as edge k brings it: a phi's value on it, a value the
		// header makes made again at its end, of what the edge brings.
		var made []*Value
		var at func(v *Value) *Value
		at = func(v *Value) *Value {
			if v == nil || v.Block != h {
				return v
			}
			if v.Op == OpPhi {
				return v.Args[k]
			}
			for j := 0; j+1 < len(made); j += 2 {
				if made[j] == v {
					return made[j+1]
				}
			}
			args := make([]*Value, len(v.Args))
			for j, a := range v.Args {
				args[j] = at(a)
			}
			if v.Op == OpBoxF64 || v.Op == OpBoxBool {
				// The edge's block's own box of the value, where it has one.
				for _, u := range p.Values {
					if u.Op == v.Op && len(u.Args) == 1 && u.Args[0] == args[0] {
						made = append(made, v, u)
						return u
					}
				}
			}
			w := f.newValue(p, v.Op, v.Type, args...)
			w.Aux, w.Const, w.Index, w.Key, w.Epoch, w.Known = v.Aux, v.Const, v.Index, v.Key, v.Epoch, v.Known
			made = append(made, v, w)
			return w
		}
		st := f.newState(*g.State)
		f.openEdit()
		for j, v := range g.State.All() {
			if v != nil && v.Block == h {
				f.setSlot(st, j, at(v))
			}
		}
		w := f.newValue(p, OpCursorOf, g.Type, at(x))
		w.Aux, w.State = g.Aux, st
		if step != nil {
			states[k] = f.newValue(p, OpCursorCell, Source, w.Args[0])
			states[k].Index = CursorState
		}
	}
	x.Uses--
	h.Values = append(h.Values[:i], h.Values[i+1:]...)
	if step != nil {
		f.stepState(h, step, states)
	}
}

// stepState gives step, in the loop header h, its cursor's state as its
// second operand: states' only one, whose edge every way to h takes, or a
// phi of them, itself on the edges back.
func (f *Func) stepState(h *Block, step *Value, states []*Value) {
	var one *Value
	n := 0
	for _, s := range states {
		if s != nil {
			one = s
			n++
		}
	}
	if n > 1 {
		one = f.alloc(Value{Op: OpPhi, Type: Source, Args: f.refsOf(len(states)), Block: h})
		for k, s := range states {
			if s == nil {
				s = one
			}
			one.Args[k] = s
			s.Uses++
		}
		h.Values = slices.Insert(h.Values, 0, one)
	}
	args := f.refsOf(2)
	args[0], args[1] = step.Args[0], one
	step.Args = args
	one.Uses++
}
