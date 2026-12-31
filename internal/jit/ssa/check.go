package ssa

import (
	"fmt"
	"slices"
)

// Check verifies f's structural invariants, which every pass must keep:
// phis lead their blocks with one argument per predecessor; every guard has a
// frame state; every value used is defined in f; an exit and a loop header
// have a frame state, as has an entry block for its guards; a block's
// successors match its kind; a frame state names tagged values alone,
// each slot at a place of its own in the frame (checkPlaces), and the
// slots read are the function's own (checkReads);
// and, once shadows are made (Finish), a phi of two slots' values has one.
func Check(f *Func) error {
	defined := map[*Value]bool{}
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			defined[v] = true
		}
	}
	use := func(where string, v *Value) error {
		if v == nil || !defined[v] {
			return fmt.Errorf("ssa: %s uses an undefined value %v", where, v)
		}
		return nil
	}
	state := func(where string, s *FrameState) error {
		if s == nil {
			return fmt.Errorf("ssa: %s has no frame state", where)
		}
		for _, v := range s.All() {
			if err := use(where+"'s state", v); err != nil {
				return err
			}
			if v.Type != Tagged {
				// A slot holds a value as the interpreter has it: a number
				// or a boolean boxed, which an exit made of nothing else.
				return fmt.Errorf("ssa: %s's state names %v (%v), of type %v, not a tagged value", where, v, v.Op, v.Type)
			}
		}
		if !s.checkSlots() {
			// Its nodes: an entry for each bit, none past its slots.
			return fmt.Errorf("ssa: %s's state's slots are malformed", where)
		}
		if err := f.checkPlaces(s); err != nil {
			return fmt.Errorf("ssa: %s's state: %w", where, err)
		}
		return nil
	}
	for _, b := range f.Blocks {
		where := fmt.Sprintf("b%d", b.ID)
		inPhis := true
		for _, v := range b.Values {
			w := fmt.Sprintf("%s %v (%v)", where, v, v.Op)
			if v.Block != b {
				return fmt.Errorf("ssa: %s records block b%d", w, v.Block.ID)
			}
			if v.Op == OpPhi {
				if !inPhis {
					return fmt.Errorf("ssa: %s follows other values", w)
				}
				if len(v.Args) != len(b.Preds) {
					return fmt.Errorf("ssa: %s has %d arguments for %d predecessors", w, len(v.Args), len(b.Preds))
				}
			} else {
				inPhis = false
			}
			for _, a := range v.Args {
				if err := use(w, a); err != nil {
					return err
				}
			}
			if err := f.checkReads(v); err != nil {
				return fmt.Errorf("ssa: %s: %w", w, err)
			}
			if v.Op.isGuard() {
				if err := state(w, v.State); err != nil {
					return err
				}
			}
		}
		switch b.Kind {
		case BlockPlain:
			if len(b.Succs) != 1 {
				return fmt.Errorf("ssa: %s is plain with %d successors", where, len(b.Succs))
			}
		case BlockIf:
			if len(b.Succs) != 2 || b.Control == nil || b.Control.Type != Bool {
				return fmt.Errorf("ssa: %s is a conditional without two successors and a bool", where)
			}
		case BlockReturn:
			if b.Control == nil || b.Control.Type != Tagged {
				return fmt.Errorf("ssa: %s returns without a tagged value", where)
			}
		case BlockExit:
			if err := state(where+" exit", b.State); err != nil {
				return err
			}
		}
		if b.Control != nil {
			if err := use(where+" control", b.Control); err != nil {
				return err
			}
		}
		if b.LoopHeader || b.PC < 0 {
			if err := state(where+" header", b.Header); err != nil {
				return err
			}
		}
		if len(b.Backedge) != len(b.Preds) {
			return fmt.Errorf("ssa: %s has %d back-edge marks for %d predecessors", where, len(b.Backedge), len(b.Preds))
		}
	}
	if err := checkDominance(f); err != nil {
		return err
	}
	origins := Origins(f)
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			o, ok := origins.Of(v)
			if !ok {
				continue
			}
			if s := v.Shadow; o == OriginAmbiguous && f.shadowed && (s == nil || s.Op != OpPhi || s.Type != Source || s.Block != v.Block) {
				return fmt.Errorf("ssa: b%d %v merges two slots' values with no shadow", v.Block.ID, v)
			}
			if o == OriginHeap && (v.Shadow == nil || v.Shadow != v.Args[0]) {
				return fmt.Errorf("ssa: b%d %v is loaded from a cell it does not name", v.Block.ID, v)
			}
		}
	}
	return nil
}

// checkDominance verifies that f is strict: each value is made where it
// dominates every use of it -- an operand or a shadow before its user in
// their block, or in a block dominating the user's; a phi's operand by the
// end of the predecessor it comes from; a frame state's slot where the
// state is taken, a value's state at the value, a block's at its end, a
// loop header's at its start but for its own block's boxes of its phis,
// and an entry's after the loads it makes. The allocator's liveness takes a value live where it is
// used as live everywhere between its definition and the use, and its
// spill classes take two values live at once only where one's definition
// dominates the other's.
func checkDominance(f *Func) error {
	d := dominators(f)
	// Each value's place in its block, by ID, from the scratch: a check
	// between Optimize's passes (checkPass) makes no garbage, and names
	// what it found wrong only when it finds it.
	sc := f.scr()
	if cap(sc.checkAt) < f.nextID {
		sc.checkAt = slices.Grow(sc.checkAt[:0], f.nextID)
	}
	at := sc.checkAt[:f.nextID]
	clear(at)
	for _, b := range f.Blocks {
		for i, v := range b.Values {
			at[v.ID] = i
		}
	}
	// made reports whether x is made before position i of block b: i is
	// len(b.Values) for its end, -1 for its start, where its phis are.
	made := func(x *Value, b *Block, i int) bool {
		if x.Block == b {
			return x.Op == OpPhi || at[x.ID] < i
		}
		return d.dominates(x.Block, b)
	}
	name := func(b *Block, v *Value) string {
		if v == nil {
			return fmt.Sprintf("b%d", b.ID)
		}
		return fmt.Sprintf("b%d %v (%v)", b.ID, v, v.Op)
	}
	// state checks s, taken at position i of b, by v or, where v is nil,
	// the block, what saying which of the block's.
	state := func(s *FrameState, b *Block, v *Value, what string, i int) error {
		if s == nil {
			return nil
		}
		for k, x := range s.All() {
			if x != nil && !made(x, b, i) {
				return fmt.Errorf("ssa: %s%s's state names %v of b%d in slot %d, which does not dominate it", name(b, v), what, x, x.Block.ID, k)
			}
		}
		return nil
	}
	for _, b := range f.Blocks {
		for i, v := range b.Values {
			if v.Op == OpPhi {
				for k, x := range v.Args {
					if p := b.Preds[k]; x != nil && !made(x, p, len(p.Values)) {
						return fmt.Errorf("ssa: %s's operand %v of b%d does not dominate its predecessor b%d", name(b, v), x, x.Block.ID, p.ID)
					}
				}
				if s := v.Shadow; s != nil && !made(s, b, -1) {
					return fmt.Errorf("ssa: %s's shadow %v of b%d does not dominate it", name(b, v), s, s.Block.ID)
				}
				continue
			}
			for _, x := range v.Args {
				if x != nil && !made(x, b, i) {
					return fmt.Errorf("ssa: %s's operand %v of b%d does not dominate it", name(b, v), x, x.Block.ID)
				}
			}
			if s := v.Shadow; s != nil && !made(s, b, i) {
				return fmt.Errorf("ssa: %s's shadow %v of b%d does not dominate it", name(b, v), s, s.Block.ID)
			}
			if err := state(v.State, b, v, "", i); err != nil {
				return err
			}
			if lo := v.LeftOut(); lo != nil {
				// The state a call made with its inlined frame left out
				// describes itself by: of the function's values, each
				// made before the call, as its own State's (callStates).
				for k, x := range lo.All() {
					if x != nil && (x.ID >= len(at) || x.Block == nil || at[x.ID] >= len(x.Block.Values) || x.Block.Values[at[x.ID]] != x) {
						return fmt.Errorf("ssa: %s's call state names %v in slot %d, which is no value of the function's", name(b, v), x, k)
					}
				}
				if err := state(lo, b, v, " call", i); err != nil {
					return err
				}
			}
		}
		if x := b.Control; x != nil && !made(x, b, len(b.Values)) {
			return fmt.Errorf("ssa: %s's control %v of b%d does not dominate it", name(b, nil), x, x.Block.ID)
		}
		if err := state(b.State, b, nil, "", len(b.Values)); err != nil {
			return err
		}
		switch {
		case b.PC < 0:
			if err := state(b.Header, b, nil, " entry", len(b.Values)); err != nil {
				return err
			}
		case b.LoopHeader:
			// At its start, where it is taken, but naming its own block's
			// boxes of its phis too, which Optimize's unboxing puts after
			// them and the allocator makes where they are read.
			if err := state(b.Header, b, nil, " header", len(b.Values)); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkDefined is the part of Check that a pass of Optimize keeps
// whatever it is in the middle of (checkPass): every value used -- an
// operand, a shadow, a control, a frame state's slot -- is one of f's, in
// the block it records; a phi has an operand for each predecessor and
// leads its block; a frame state's slots each have a place of their own
// (checkPlaces), and none but the function's own are read (checkReads). Its table is the scratch's, and it names what it found
// wrong only when it finds it.
func checkDefined(f *Func) error {
	sc := f.scr()
	sc.checkDefined = growFlags(sc.checkDefined, f.nextID)
	defined := sc.checkDefined[:f.nextID]
	clear(defined)
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Block != b {
				return fmt.Errorf("ssa: b%d %v (%v) records block b%d", b.ID, v, v.Op, v.Block.ID)
			}
			defined[v.ID] = true
		}
	}
	use := func(b *Block, v *Value, what string, x *Value) error {
		if x == nil || x.ID < len(defined) && defined[x.ID] {
			return nil
		}
		if v == nil {
			return fmt.Errorf("ssa: b%d%s uses an undefined value %v (%v)", b.ID, what, x, x.Op)
		}
		return fmt.Errorf("ssa: b%d %v (%v)%s uses an undefined value %v (%v)", b.ID, v, v.Op, what, x, x.Op)
	}
	state := func(b *Block, v *Value, what string, s *FrameState) error {
		if s == nil {
			return nil
		}
		for _, x := range s.All() {
			if err := use(b, v, what, x); err != nil {
				return err
			}
		}
		if err := f.checkPlaces(s); err != nil {
			return fmt.Errorf("ssa: b%d%s: %w", b.ID, what, err)
		}
		return nil
	}
	for _, b := range f.Blocks {
		inPhis := true
		var last *FrameState
		for _, v := range b.Values {
			if v.Op == OpPhi {
				if !inPhis {
					return fmt.Errorf("ssa: b%d %v (phi) follows other values", b.ID, v)
				}
				if len(v.Args) != len(b.Preds) {
					return fmt.Errorf("ssa: b%d %v (phi) has %d arguments for %d predecessors", b.ID, v, len(v.Args), len(b.Preds))
				}
			} else {
				inPhis = false
			}
			for _, x := range v.Args {
				if err := use(b, v, "", x); err != nil {
					return err
				}
			}
			if err := use(b, v, "'s shadow", v.Shadow); err != nil {
				return err
			}
			if err := f.checkReads(v); err != nil {
				return fmt.Errorf("ssa: b%d: %w", b.ID, err)
			}
			if v.State != last {
				if err := state(b, v, "'s state", v.State); err != nil {
					return err
				}
				last = v.State
			}
		}
		if err := use(b, nil, " control", b.Control); err != nil {
			return err
		}
		if err := state(b, nil, "'s state", b.State); err != nil {
			return err
		}
		if err := state(b, nil, "'s header", b.Header); err != nil {
			return err
		}
	}
	return nil
}

// checkPass checks f once Optimize's pass, named so, is done
// (checkDefined, checkDominance), where
// CheckPasses is set or the build has quickjs_verify, and panics with
// what the pass broke, which names it: a pass that leaves a use of a
// value it took out of the function fails there, not as the backend's
// refusal of the compile later. Off, it costs a test of the field.
func (f *Func) checkPass(pass string) {
	if verifyLiveness || f.CheckPasses {
		f.checkPassNow(pass)
	}
}

// checksPass reports whether a function of the verifier's build that is as
// large as those made for a linear compile's sake is checked after this pass:
// after each fourth, or all the checks together take longer than all else.
// What a pass breaks is found after it in the smaller ones, which are nearly
// all there are.
func (f *Func) checksPass() bool {
	const large = 10_000
	f.passes++
	return f.CheckPasses || f.NumValues() < large || f.passes%4 == 0
}

// checkPassNow is checkPass's check, out of line.
//
//go:noinline
func (f *Func) checkPassNow(pass string) {
	if !f.checksPass() {
		return
	}
	err := checkDefined(f)
	if err == nil {
		err = checkDominance(f)
	}
	if err == nil {
		err = checkHolders(f)
	}
	if err == nil {
		err = checkGoCalls(f)
	}
	if err != nil {
		panic(fmt.Sprintf("ssa: after %s: %v", pass, err))
	}
}

// checkNumbers checks the numbers of the blocks while they are filled, in a
// build that checks what it learns (checksLearned): that no two blocks have
// one, and that none's is past the tables. What the builder knows of a
// block -- its frame, its role, whether it is filled, the values its slots
// have at its end -- is in tables by the block's number, where one block
// would be taken for another.
func (b *builder) checkNumbers() {
	if b.checksLearned() {
		if err := b.numbered(); err != nil {
			panic(fmt.Sprintf("ssa: while the blocks are filled: %v", err))
		}
	}
}

// numbered is checkNumbers' check.
func (b *builder) numbered() error {
	seen := make([]*Block, len(b.filled))
	for _, blk := range b.f.Blocks {
		if blk.ID >= min(len(b.filled), len(b.sealed), len(b.last), len(b.incomplete)) {
			return fmt.Errorf("the block at %d is b%d, past the tables' %d", blk.PC, blk.ID, len(b.filled))
		}
		if o := seen[blk.ID]; o != nil {
			return fmt.Errorf("the blocks at %d and at %d are both b%d", o.PC, blk.PC, blk.ID)
		}
		seen[blk.ID] = blk
	}
	return nil
}

// checkGoCalls checks that every call says what it calls, whose first callee
// the passes read (classify), but for one keepAcrossStores left to Go for
// want of cells (KeepsFull), and that none is of an operation of Go the
// backend makes inside others alone (goWithin), of which the passes, that
// take such an operation by the value it is in, would know nothing.
func checkGoCalls(f *Func) error {
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op != OpCall {
				continue
			}
			if len(v.Calls()) == 0 {
				if f.KeepsFull && v.IC != nil {
					continue
				}
				return fmt.Errorf("v%d is a call with no callee", v.ID)
			}
			for _, c := range v.Calls() {
				if uint64(goWithin)>>c.Go&1 != 0 {
					return fmt.Errorf("v%d calls operation %d of Go, which is made inside others alone", v.ID, c.Go)
				}
			}
		}
	}
	return nil
}

// checkBindings is checkBindingPhis where checkPass checks, panicking with
// what it finds after pass: of every marked phi once the function is built,
// while each operand is the very value the binding was given, and of those
// about to be read again (rematerializeUpvalues), all of whose operands are
// reads. Between, a phi that is a number has become one of the numbers
// themselves, boxed anew where it is, a value nothing stored.
func (f *Func) checkBindings(pass string, phis []*Value) {
	if verifyLiveness || f.CheckPasses {
		if err := checkBindingPhis(f, phis); err != nil {
			panic(fmt.Sprintf("ssa: after %s: %v", pass, err))
		}
	}
}

// checkBindingPhis reports a phi, of those marked as a captured binding's
// (Value's Binding) or, if phis is not nil, of phis, that may not be what
// the binding's cell holds where it is: an edge whose operand is neither
// read from the cell, as a load or such a phi, nor written to it, after
// everything that may have written the cell on every path to the edge. It
// follows the operations, not the builder's account of the slots that made
// the marks.
func checkBindingPhis(f *Func, phis []*Value) error {
	seen := make([]int, 0, len(f.Blocks))
	for _, b := range f.Blocks {
		seen = append(seen, make([]int, max(0, b.ID+1-len(seen)))...)
	}
	stamp := 0
	var work []*Block
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op != OpPhi {
				break
			}
			if v.Type != Tagged || v.Binding == 0 || phis != nil && !slices.Contains(phis, v) {
				continue
			}
			for i, a := range v.Args {
				stamp++
				work = append(work[:0], b.Preds[i])
				seen[b.Preds[i].ID] = stamp
				for len(work) > 0 {
					p := work[len(work)-1]
					work = work[:len(work)-1]
					holds, by := f.bindingHolds(p, a, v.Binding)
					if by != nil {
						return fmt.Errorf("%v of binding %d merges %v from b%d, which %v (%v in b%d) may have written over", v, v.Binding, a, b.Preds[i].ID, by, by.Op, p.ID)
					}
					if holds {
						continue
					}
					if len(p.Preds) == 0 {
						return fmt.Errorf("%v of binding %d merges %v from b%d, which the binding was never given on the way", v, v.Binding, a, b.Preds[i].ID)
					}
					for _, q := range p.Preds {
						if seen[q.ID] != stamp {
							seen[q.ID] = stamp
							work = append(work, q)
						}
					}
				}
			}
		}
	}
	return nil
}

// bindingHolds reports whether b, walked from its end, reads a from the
// cell of binding or writes a to it, or the operation it meets before,
// which may write another value there; neither, where b does nothing to
// the cell.
func (f *Func) bindingHolds(b *Block, a *Value, binding int32) (holds bool, by *Value) {
	for i := len(b.Values) - 1; i >= 0; i-- {
		v := b.Values[i]
		if v == a && bindingRead(a) == binding {
			return true, nil
		}
		if v.Op == OpPropWrite && v.Upvalue || v.Op == OpCellNumStore {
			c := v.Args[0]
			if c.Op != OpUpvalueCell {
				continue
			}
			switch {
			case int32(2*c.Index+c.Aux)+1 == binding && c.Aux < 2:
				if v.Args[1] == a {
					return true, nil
				}
				return false, v
			case c.Aux < 2:
				// Another binding of the function's, in another cell.
				continue
			case v.Op == OpCellNumStore:
				// A module variable's number, of an inlined callee's: typed
				// code reads such a variable as a number (OpCellNumLoad),
				// and a phi of tagged values is none's.
				continue
			}
			// An inlined callee's binding, which may be this one.
			return false, v
		}
		if v.Op == OpCall && runsScript(v) {
			if k := int(binding-1) / 2; binding%2 == 0 && (k >= len(f.assignedCells) || !f.assignedCells[k]) {
				// A captured local no closure assigns, which no call does.
				continue
			}
			return false, v
		}
	}
	return false, nil
}

// runsScript reports whether call v may run script, which may write any
// captured binding a closure assigns: one of a function native code calls,
// or of Go's making a call (GoCall, but a typeof's). An instruction on the
// frame (GoHost) runs none, as exitReadsRef has it, and is taken for one that
// does out of caution. Go refuses, before it does anything, whatever else
// would, and a scope's end (GoClose) gives the locals closures captured new
// cells that hold what theirs hold.
func runsScript(v *Value) bool {
	sites := v.Calls()
	for _, s := range sites {
		if s.Go == 0 && !s.Alloc && !s.Receiver && !s.Push && !s.Pop || s.Go == GoCall && !s.TypeOf || s.Go == GoHost {
			return true
		}
	}
	return len(sites) == 0
}

// checkHolders verifies that of every cell of f something is known to keep
// the object it is in while a value read from it may be read there again: a
// value of the function's, which Holder names and the passes and the backend
// keep, or what heldBy names. A cell of neither is one nobody asked about: a
// new operation, or a new form of one, whose object a store or a call may
// drop with values read from it still in use.
func checkHolders(f *Func) error {
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Type == Source && v.Op != OpPhi && v.Holder() == nil && heldBy(v) == "" {
				return fmt.Errorf("b%d %v (%v, Aux %d) is a cell nothing is known to hold: Holder names no value, heldBy no reason", b.ID, v, v.Op, v.Aux)
			}
		}
	}
	return nil
}

// heldBy says what keeps the object cell is in, where Holder names no value
// of the function's that does, or "" where nothing is known to. Each is a
// reason the object outlives the code's use of the cell whatever the code
// stores or calls.
func heldBy(cell *Value) string {
	switch cell.Op {
	case OpConstSource, OpLocalCell:
		return "the frame"
	case OpKeep, OpCallCell, OpBigCell:
		return "the context, whose keep cell it is"
	case OpUpvalueCell:
		switch cell.Aux {
		case 0:
			return "the closure running"
		case 1:
			return "the context, whose cells they are until they are closed"
		case 2:
			return "the closure inlined, which the code holds"
		}
	case OpPropCell:
		if cell.MethodCell() != 0 {
			return "the code, which holds the protected method"
		}
		if len(cell.Args) == 0 {
			return "the VM, whose binding's or global object it is"
		}
	case OpGlobalCell, OpLexCell, OpBindingCell:
		return "the realm"
	case OpHolderCell, OpStringProp:
		return "the code, which holds the prototypes it reads"
	case OpStringMethod:
		return "the context, whose copy it is"
	case OpConstCell:
		return "the code or the VM, which holds the constant"
	case OpStringChar, OpCodeChar, OpCodeCharOr, OpSubstringChar, OpStringAtOr, OpTypeofCell:
		return "the VM, whose table it is"
	}
	return ""
}
