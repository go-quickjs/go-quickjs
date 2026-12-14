package ssa

import (
	"fmt"
	"slices"
)

// Check verifies f's structural invariants, which every pass must keep:
// phis lead their blocks with one argument per predecessor; every guard has a
// frame state; every value used is defined in f; an exit and a loop header
// have a frame state, as has an entry block for its guards; a block's
// successors match its kind; a frame state names tagged values alone;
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
// leads its block. Its table is the scratch's, and it names what it found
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

// checkPassNow is checkPass's check, out of line.
//
//go:noinline
func (f *Func) checkPassNow(pass string) {
	err := checkDefined(f)
	if err == nil {
		err = checkDominance(f)
	}
	if err != nil {
		panic(fmt.Sprintf("ssa: after %s: %v", pass, err))
	}
}
