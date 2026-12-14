package ssa

// Values numbered in the facts' walk (knownFacts). An operation whose
// value -- and whether it exits -- its operands and its own constants
// decide alone (numbered) computes, where one of the same operation and
// operands dominates it, what that one computed, and had that one
// exited, the code would not be here: it is that value. The walk holds,
// at each block, the numbered values of the blocks that dominate it, by a
// hash of what each computes, and its undo log takes each out as the walk
// leaves the block that made it: what a merge has is its dominator's,
// what a loop's header has the values the loop is entered with, which no
// store or call in the loop changes. The walk numbers a value once its
// operands are what replaced them, a load found again among them, so
// that two operations of one value read twice are one.
//
// Constants are not numbered -- each use has its own, which the backend
// makes where it is used -- but are told apart as operands by what they
// are. A comparison its block's branch tests is left to the branch,
// which jumps on the flags of its own compare (mir's fused tests): it is
// neither numbered nor found, where a boolean kept live from an earlier
// block would be tested again.

// numbered reports whether the walk numbers the values of op: the
// arithmetic, conversions and comparisons of numbers, int32s, booleans
// and words, none of which reads memory, writes, calls or exits, and a
// strict or loose equality of two values (OpEqTagged), which exits for
// two strings of one length or for operands it would convert, as one of
// the same operands before it would have. Not a box: one the frame
// states alone use is made where the code exits, and one found would
// have every state that names it rewritten, its slots' nodes copied.
func numbered(op Op) bool {
	switch op {
	case OpAddF64, OpSubF64, OpMulF64, OpDivF64, OpNegF64, OpTruthF64, OpCmpF64, OpNot, OpStrictNullish, OpEqTagged,
		OpToInt32, OpAndI32, OpOrI32, OpXorI32, OpShlI32, OpSarI32, OpShrU32, OpNotI32, OpMulI32, OpClz32,
		OpI32ToF64, OpU32ToF64, OpBoolToF64, OpBoolToI32, OpAddI32, OpSubI32, OpCmpI32,
		OpDivI32, OpDivU32, OpRemI32, OpRemU32,
		OpSqrtF64, OpAbsF64, OpMaxF64, OpMinF64, OpFloorF64, OpCeilF64, OpTruncF64, OpRoundF64, OpSignF64, OpFroundF64,
		OpNumberF64,
		OpAddW, OpSubW, OpMulW, OpAndW, OpOrW, OpXorW, OpShlW, OpShrW, OpSarW, OpZextW, OpSextW, OpCmpI64:
		return true
	}
	return false
}

// commutes reports whether op's two operands may be swapped, the value
// the same: a sum, a product, a minimum or a maximum of numbers, an
// int32's sum, product and bitwise and, or and xor, an equality.
func commutes(op Op) bool {
	switch op {
	case OpAddF64, OpMulF64, OpMinF64, OpMaxF64, OpAddI32, OpMulI32, OpAndI32, OpOrI32, OpXorI32, OpEqTagged:
		return true
	}
	return false
}

// constant reports whether op makes a constant, which an operand is
// known by.
func constant(op Op) bool {
	return op == OpConst || op == OpConstF64 || op == OpConstI32 || op == OpConstI64
}

// branchTested reports whether v is a comparison its block's branch
// tests, which the walk leaves to the branch.
func branchTested(v *Value) bool {
	if v.Block == nil || v.Block.Control != v {
		return false
	}
	switch v.Op {
	case OpNot, OpTruthF64, OpCmpF64, OpCmpI64, OpCmpI32, OpStrictNullish:
		return true
	}
	return false
}

// mixKey folds x into the hash h.
func mixKey(h, x uint64) uint64 {
	h = (h ^ x) * 0x9e3779b97f4a7c15
	return h ^ h>>29
}

// operandKey is what a numbered value's hash takes of its operand a: a
// constant's operation, type and bits, any other's ID.
func operandKey(a *Value) uint64 {
	if constant(a.Op) {
		return mixKey(uint64(a.Op)|uint64(a.Type)<<8|uint64(a.Const.Kind)<<16|1<<63, a.Const.Bits)
	}
	return uint64(a.ID)
}

// sameOperand reports whether a and b are one operand: the same value,
// or constants of one operation, type and bits.
func sameOperand(a, b *Value) bool {
	return a == b || constant(a.Op) && a.Op == b.Op && a.Type == b.Type && a.Const == b.Const
}

// numberHash is the hash of what v computes: its operation, type and
// constants, and its operands, in either order where they commute.
func numberHash(v *Value) uint64 {
	h := mixKey(uint64(v.Op)|uint64(v.Type)<<8|uint64(uint32(v.Aux))<<16, uint64(v.Index))
	h = mixKey(h, uint64(v.Key)<<32|uint64(v.Const.Kind))
	h = mixKey(h, v.Const.Bits)
	if commutes(v.Op) && len(v.Args) == 2 {
		x, y := operandKey(v.Args[0]), operandKey(v.Args[1])
		if x > y {
			x, y = y, x
		}
		return mixKey(mixKey(h, x), y)
	}
	for _, a := range v.Args {
		h = mixKey(h, operandKey(a))
	}
	return h
}

// sameNumber reports whether v computes what w does.
func sameNumber(v, w *Value) bool {
	if v.Op != w.Op || v.Type != w.Type || v.Aux != w.Aux || v.Index != w.Index || v.Key != w.Key || v.Const != w.Const ||
		v.Epoch != w.Epoch || len(v.Args) != len(w.Args) {
		return false
	}
	same := true
	for i, a := range v.Args {
		if !sameOperand(a, w.Args[i]) {
			same = false
			break
		}
	}
	if !same && commutes(v.Op) && len(v.Args) == 2 {
		same = sameOperand(v.Args[0], w.Args[1]) && sameOperand(v.Args[1], w.Args[0])
	}
	return same
}

// resetNumbered empties the walk's table of numbered values, sized for n
// of them: twice as many slots, or none for none.
func (k *factScratch) resetNumbered(n int) {
	k.numberedN = 0
	if n == 0 {
		k.numbered = k.numbered[:0]
		return
	}
	size := 16
	for size < 2*n {
		size <<= 1
	}
	if cap(k.numbered) < size {
		k.numbered = make([]*Value, size)
		return
	}
	k.numbered = k.numbered[:size]
	clear(k.numbered)
}

// number is the walk's numbering of v (numbered): the value available
// that computes what v does replaces it, or v is available from here on,
// in the blocks its block dominates, the undo log taking it out. A table
// past half full takes no more: a value it does not take is left as it
// is. The table is of open addressing, each slot found from the hash on;
// the log takes its entries out in the reverse of the order it put them
// in, so that every entry left is found where it was put.
func (k *factScratch) number(v *Value) {
	if len(k.numbered) == 0 || branchTested(v) {
		return
	}
	mask := uint64(len(k.numbered) - 1)
	for i := numberHash(v) & mask; ; i = (i + 1) & mask {
		w := k.numbered[i]
		if w == nil {
			if 2*(k.numberedN+1) > len(k.numbered) {
				return
			}
			k.numbered[i] = v
			k.numberedN++
			k.undo = append(k.undo, factUndo{at: int32(i), table: factNumbered})
			return
		}
		if sameNumber(v, w) {
			k.subst[v.ID] = w
			k.counts.Numbered++
			return
		}
	}
}
