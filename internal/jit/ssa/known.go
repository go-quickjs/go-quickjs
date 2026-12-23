package ssa

import (
	"math"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// A branch whose condition is known as the graph is built goes the one way
// (foldBranch): the edge not taken is left out, and each block it alone
// reached, so that where the ways meet a slot has the taken one's value and
// no phi of both. What makes a condition known is mostly an inlined
// callee's frame: an argument the call gives as a constant, a parameter it
// does not give, a callee that returns nothing -- `Parent.call(this, x) ||
// this` -- or a construction's receiver.

// valueKind is what kind of value v, tagged, always is: a primitive's, or
// knownObject, or knownUnknown.
type valueKind uint8

const (
	knownUnknown valueKind = iota
	knownUndefined
	knownNull
	knownBoolean
	knownNumber
	knownString
	knownObject
)

// kindOf is v's kind, as the graph built so far says: a constant's, a boxed
// value's, a construction's receiver's; or, of a phi, the one
// all its operands have, each no phi itself. A phi whose block has
// predecessors still to be filled has no operands yet, and no kind.
func kindOf(v *Value) valueKind {
	if v.Op != OpPhi {
		return kindOfOne(v)
	}
	k := knownUnknown
	for i, a := range v.Args {
		if ak := kindOfOne(a); i == 0 {
			k = ak
		} else if ak != k {
			return knownUnknown
		}
	}
	return k
}

func kindOfOne(v *Value) valueKind {
	switch v.Op {
	case OpBoxF64:
		return knownNumber
	case OpBoxBool:
		return knownBoolean
	case OpBoxObject:
		return knownObject
	case OpKept:
		// A construction's receiver, inlined, from its pool.
		if c := v.Args[1]; c.Op == OpCall && len(c.Calls()) == 1 && c.Calls()[0].Receiver {
			return knownObject
		}
	case OpConst:
		switch v.Const.Kind {
		case ir.Undefined:
			return knownUndefined
		case ir.Null:
			return knownNull
		case ir.Boolean:
			return knownBoolean
		case ir.Number:
			return knownNumber
		case ir.String:
			return knownString
		}
	}
	return knownUnknown
}

// truthOf is ToBoolean of v, tagged, where it is known.
func truthOf(v *Value) (truth, ok bool) {
	if v.Op != OpPhi {
		return truthOfOne(v)
	}
	for i, a := range v.Args {
		t, known := truthOfOne(a)
		if !known || i > 0 && t != truth {
			return false, false
		}
		truth, ok = t, true
	}
	return truth, ok
}

func truthOfOne(v *Value) (truth, ok bool) {
	switch kindOfOne(v) {
	case knownUndefined, knownNull:
		return false, true
	case knownObject:
		return true, true
	case knownBoolean:
		if v.Op == OpConst {
			return v.Const.Bits != 0, true
		}
	case knownNumber:
		if n, known := numberOf(v); known {
			return n != 0 && n == n, true
		}
	}
	return false, false
}

// numberOf is the double v, a constant or a constant boxed, is.
func numberOf(v *Value) (float64, bool) {
	if v.Op == OpBoxF64 {
		v = v.Args[0]
	}
	if v.Op == OpConstF64 || v.Op == OpConst && v.Const.Kind == ir.Number {
		return math.Float64frombits(v.Const.Bits), true
	}
	return 0, false
}

// equalityOf is x == y, or, strict, x === y, where it is known: of two
// values of kinds that are never equal, of null and undefined, or of two
// constants of one kind.
func equalityOf(x, y *Value, strict bool) (equal, ok bool) {
	kx, ky := kindOf(x), kindOf(y)
	if kx == knownUnknown || ky == knownUnknown {
		return false, false
	}
	nullish := func(k valueKind) bool { return k == knownUndefined || k == knownNull }
	switch {
	case nullish(kx) && nullish(ky):
		return kx == ky || !strict, true
	case nullish(kx) || nullish(ky):
		return false, true
	case kx != ky:
		// Loosely, one may convert to the other's.
		return false, strict
	case kx == knownBoolean && x.Op == OpConst && y.Op == OpConst:
		return x.Const.Bits == y.Const.Bits, true
	case kx == knownNumber:
		a, aok := numberOf(x)
		b, bok := numberOf(y)
		return a == b, aok && bok
	}
	return false, false
}

// typeIs is typeof v === typ, a name of the ir package's (ir.TypeNumber),
// where it is known. An object's is unknown, which may be a function.
func typeIs(v *Value, typ int) (is, ok bool) {
	switch kindOf(v) {
	case knownUndefined:
		return typ == ir.TypeUndefined, true
	case knownNull:
		return typ == ir.TypeObject, true
	case knownBoolean:
		return typ == ir.TypeBoolean, true
	case knownNumber:
		return typ == ir.TypeNumber, true
	case knownString:
		return typ == ir.TypeString, true
	}
	return false, false
}

// knownBool is the boolean in, a Not, a comparison, a type test or a
// branch's condition, is known to be in blk.
func (b *builder) knownBool(blk *Block, in *ir.Instruction) (truth, ok bool) {
	if b.askFirst != nil && b.asksFirst(blk) {
		return false, false
	}
	// operand is an operand's value, a literal's no value of the graph's.
	operand := func(o ir.Operand, i int) *Value {
		if o.Slot >= 0 {
			v := b.read(o.Slot, blk)
			if b.cur.p.NewTarget && b.cur.site.Construct && b.cur.site.Window && v == b.read(b.cur.base, blk) {
				// new.target of a construction inlined: the function its
				// call checked it constructs with.
				b.literals[i] = Value{Op: OpBoxObject, Type: Tagged}
				return &b.literals[i]
			}
			return v
		}
		b.literals[i] = Value{Op: OpConst, Type: Tagged, Const: o.Literal}
		return &b.literals[i]
	}
	switch in.Op {
	case ir.TypeTest:
		is, ok := typeIs(operand(in.Left, 0), int(in.Key))
		return is == in.When, ok
	case ir.Unary:
		t, ok := truthOf(operand(in.Left, 0))
		return !t, ok
	}
	switch in.Operator {
	case ir.Truth:
		return truthOf(operand(in.Left, 0))
	case ir.Nullish:
		k := kindOf(operand(in.Left, 0))
		return k == knownUndefined || k == knownNull, k != knownUnknown
	case ir.Eq, ir.Ne:
		eq, ok := equalityOf(operand(in.Left, 0), operand(in.Right, 1), in.Strict)
		return eq == (in.Operator == ir.Eq), ok
	case ir.Lt, ir.Le, ir.Gt, ir.Ge:
		x, xok := numberOf(operand(in.Left, 0))
		y, yok := numberOf(operand(in.Right, 1))
		if !xok || !yok {
			return false, false
		}
		switch in.Operator {
		case ir.Lt:
			return x < y, true
		case ir.Le:
			return x <= y, true
		case ir.Gt:
			return x > y, true
		}
		return x >= y, true
	}
	return false, false
}

// boolean is the boolean t, a value of blk.
func (b *builder) boolean(blk *Block, t bool) *Value {
	v := b.f.newValue(blk, OpConst, Tagged)
	v.Const = ir.Bool(t)
	return v
}

// foldBranch ends blk, whose filling is at the branch that ends it, with
// the one way its condition, truth, takes. A block nothing reaches then is
// dropped when its turn to be filled comes (reached), and what only it
// reaches in its turn. It reports false, and does nothing, where both ways
// are one block, and for a loop's test before its first turn that lets it
// in: what follows the loop is reached from the loop still, so nothing is
// left out, while a loop after it, whose guards the first's body then makes
// on every way to it, would no longer be peeled for one of them (decidePeel)
// and so lose what else its copy takes out, the loads of what it reads.
func (b *builder) foldBranch(blk *Block, truth bool) bool {
	if blk.Kind != BlockIf || len(blk.Succs) != 2 || blk.Succs[0] == blk.Succs[1] {
		return false
	}
	keep, gone := blk.Succs[0], blk.Succs[1]
	if !truth {
		keep, gone = gone, keep
	}
	if keep.ID < len(b.peelFirst) && b.peelFirst[keep.ID] != 0 ||
		slices.Contains(keep.Backedge, true) && !keep.Backedge[slices.Index(keep.Preds, blk)] {
		return false
	}
	blk.Kind, blk.Control, blk.Succs = BlockPlain, nil, b.f.blocksOf(keep)
	b.f.Folded++
	b.cut(blk, gone)
	return true
}

// cut takes from, which goes elsewhere or is dropped, out of to's
// predecessors, which may be all to's sealing waited for -- or all that
// reached it.
func (b *builder) cut(from, to *Block) {
	cutEdge(from, to)
	if !b.leaveLoop(to) {
		b.trySeal(to)
	}
}

// leaveLoop drops the loop with header h, already filled, where its own way
// around is all that is left to lead to it, so that no entry reaches it,
// and reports whether it did: a peeled loop's own blocks, filled before its
// first turn's (decidePeel), when that turn turns out never to go on to
// them, as in
//
//	let s = 5; while (1) { if (s > 0) break; !o } return s
//
// Its blocks have an edge still to the block after the loop, filled later,
// whose reads of a slot would ask them: each with one predecessor, asked in
// turn, around the ring, which no definition ends. So the edges out of the
// loop are cut with it. One to a block both filled and sealed stays until
// all are filled (leaveUnreached): what such a block asks ends at h, never
// sealed, which has a phi for any slot.
func (b *builder) leaveLoop(h *Block) bool {
	if h.ID >= len(b.filled) || !b.filled[h.ID] || b.sealed[h.ID] || len(h.Preds) == 0 || slices.Contains(h.Backedge, false) {
		return false
	}
	loop := append(b.foldWork[:0], h)
	b.drop(h)
	for i := 0; i < len(loop); i++ {
		if len(loop[i].Preds) == 0 {
			// An entry in the loop's body.
			for _, x := range loop {
				b.dropped[x.ID] = false
			}
			b.foldWork = loop
			return false
		}
		for _, p := range loop[i].Preds {
			if !b.peelDropped(p) {
				loop = append(loop, p)
				b.drop(p)
			}
		}
	}
	b.foldWork = nil // cut may come here again
	for _, x := range loop {
		for _, s := range x.Succs {
			if !b.peelDropped(s) && !(b.filled[s.ID] && b.sealed[s.ID]) {
				b.cut(x, s)
			}
		}
	}
	b.foldWork = loop
	return true
}

// cutEdge takes from out of to's predecessors, to's phis not made yet, or
// their operands not.
func cutEdge(from, to *Block) {
	preds, back := to.Preds[:0], to.Backedge[:0]
	for i, p := range to.Preds {
		if p != from {
			preds, back = append(preds, p), append(back, to.Backedge[i])
		}
	}
	to.Preds, to.Backedge = preds, back
}

// drop marks x left out of the function: a block of a copy unpeeled
// (unpeel), or one no edge reaches (reached).
func (b *builder) drop(x *Block) {
	for len(b.dropped) <= x.ID {
		b.dropped = append(b.dropped, false)
	}
	b.dropped[x.ID] = true
}

// reached reports whether an edge reaches blk, whose turn to be filled has
// come, now that branches of known conditions have been folded; it is
// dropped where none does, with every block that leads to it. The blocks are
// filled in reverse post-order, so that one an edge reaches has a
// predecessor filled before it, but where a loop is entered elsewhere than
// at its header -- an entry in its body, its header no longer reached from
// above -- which the blocks not filled yet that lead to blk say (reorder has
// the blocks put in order again).
func (b *builder) reached(blk *Block) bool {
	if b.f.Folded == 0 {
		return true
	}
	at := func(x *Block) bool {
		return x.ID < len(b.filled) && b.filled[x.ID] || x.PC < 0 && len(x.Preds) == 0
	}
	if at(blk) || slices.ContainsFunc(blk.Preds, at) {
		return true
	}
	up := append(b.foldWork[:0], blk)
	b.drop(blk)
	for i := 0; i < len(up); i++ {
		for _, p := range up[i].Preds {
			if at(p) {
				for _, x := range up {
					b.dropped[x.ID] = false
				}
				b.foldWork, b.reorder = up, true
				return true
			}
			if !b.peelDropped(p) {
				up = append(up, p)
				b.drop(p)
			}
		}
	}
	b.foldWork = nil // cut may use it (leaveLoop)
	for _, x := range up {
		for _, s := range x.Succs {
			if !b.peelDropped(s) {
				b.cut(x, s)
			}
		}
	}
	b.foldWork = up
	return false
}

// leaveUnreached takes the blocks no entry reaches out of the function,
// once every block is filled: those dropped, and, where branches were
// folded, any filled before that was known -- a peeled loop's own, filled
// before its first iteration, which never goes round (decidePeel) -- with
// the operands phis have for them.
func (b *builder) leaveUnreached() {
	f := b.f
	if f.Folded == 0 {
		if len(b.dropped) != 0 {
			f.Blocks = slices.DeleteFunc(f.Blocks, b.peelDropped)
		}
		return
	}
	seen := make([]bool, b.nextBlock)
	order := make([]*Block, 0, len(f.Blocks))
	var visit func(*Block)
	visit = func(blk *Block) {
		if seen[blk.ID] {
			return
		}
		seen[blk.ID] = true
		for i := len(blk.Succs) - 1; i >= 0; i-- {
			visit(blk.Succs[i])
		}
		order = append(order, blk)
	}
	for i := len(f.Entries) - 1; i >= 0; i-- {
		visit(f.Entries[i].Block)
	}
	filled := false
	for _, blk := range f.Blocks {
		if !seen[blk.ID] {
			filled = filled || b.filled[blk.ID]
			b.drop(blk)
			if fr := b.frameAt(blk); fr != b.root && blk == fr.start {
				fr.unreached = true
			}
			continue
		}
		for i := len(blk.Preds) - 1; i >= 0; i-- {
			if seen[blk.Preds[i].ID] {
				continue
			}
			blk.Preds = slices.Delete(blk.Preds, i, i+1)
			blk.Backedge = slices.Delete(blk.Backedge, i, i+1)
			for _, v := range blk.Values {
				if v.Op == OpPhi {
					v.Args = slices.Delete(v.Args, i, i+1)
				}
			}
		}
	}
	if b.reorder {
		slices.Reverse(order)
		f.Blocks = append(f.Blocks[:0], order...)
	} else {
		f.Blocks = slices.DeleteFunc(f.Blocks, b.peelDropped)
	}
	if filled {
		recount(f)
	}
}
