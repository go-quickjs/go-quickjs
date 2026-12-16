package mir

import "github.com/go-quickjs/go-quickjs/internal/jit/ssa"

// localArithmetic checks a short interval before spilling at full register
// pressure. R11 may serve as scratch in the definition before its result
// is written. Borrowing DX also constrains the definition itself.
func (sc *scanState) localArithmetic(it *interval, stack bool) *ssa.Value {
	v := it.v
	b := v.Block
	if b == nil || v.Op == ssa.OpPhi || it.end-it.start > 24 || it.end <= it.start {
		return nil
	}
	first := sc.start[b.ID] + 1
	if it.start < first || it.end >= first+len(b.Values) || b.Values[it.start-first] != v {
		return nil
	}
	if !arithmeticOp(v) {
		switch v.Op {
		case ssa.OpToInt32, ssa.OpCheckI32, ssa.OpObjectOf, ssa.OpArrayOf, ssa.OpIndexedOf:
			// setG writes the result after the checks and conversions.
		default:
			return nil
		}
	}
	window := b.Values[it.start-first : it.end-first+1]
	last := window[len(window)-1]
	if stack {
		// Stack is saved before the definition and restored just after
		// the final instruction. Neither instruction can be left lazy.
		if sc.c.skipValue(last) || last.Op == ssa.OpToInt32 {
			return nil
		}
	} else {
		window = window[1:]
	}
	if !sc.c.arithmeticWindow(window, stack) {
		return nil
	}
	return last
}

// arithmeticWindow checks the instructions for which a fixed register
// can remain lent, including the gap between two loans of DX.
func (c *core) arithmeticWindow(window []*ssa.Value, stack bool) bool {
	for _, x := range window {
		if c.skipValue(x) {
			continue
		}
		if stack {
			// The frame bases serve other purposes through this stretch.
			// A rematerialized load or guard can read a frame home, and a
			// keep cell with no location is an address from Stack's
			// register (gpr's kvr), lent here.
			if x.Op == ssa.OpLoadSlot {
				return false
			}
			for _, a := range x.Args {
				if _, keep := keepCellIndex(a); keep || a.Op == ssa.OpLoadSlot || pointerGuard(a.Op) {
					return false
				}
			}
		}
		if !arithmeticOp(x) || !c.arithmeticArgs(x) {
			return false
		}
	}
	return true
}

// stackRun is a stretch that keeps Stack in SI and Locals in X15.
// It can cover several disjoint intervals allocated to DX.
type stackRun struct{ first, last *ssa.Value }

// lendStack records DX lent to interval it, whose last value is last: the
// block's latest stack run takes it in too where the arithmetic between
// that run's end (previousEnd) and it keeps the run's window (Stack in SI,
// Locals in X15), else it starts a run of its own.
func (sc *scanState) lendStack(it *interval, last *ssa.Value, previousEnd int) {
	c, b := sc.c, it.v.Block
	if n := len(c.stackRuns); n != 0 {
		run := &c.stackRuns[n-1]
		if run.last.Block == b {
			first := sc.start[b.ID] + 1
			if c.arithmeticWindow(b.Values[previousEnd-first+1:it.start-first], true) {
				run.last = last
				return
			}
		}
	}
	if c.stackFirst == nil {
		c.stackFirst = c.int32s(len(sc.start))
	}
	if c.stackFirst[b.ID] == 0 {
		c.stackFirst[b.ID] = int32(len(c.stackRuns)) + 1
	}
	c.stackRuns = append(c.stackRuns, stackRun{it.v, last})
}

// arithmeticArgs excludes materializations that can call out of line or
// use an extra scratch. A constant takes just the destination register.
func (c *core) arithmeticArgs(v *ssa.Value) bool {
	for _, a := range v.Args {
		if c.isLazy(a) && a.Op != ssa.OpConstI32 && a.Op != ssa.OpConst {
			return false
		}
		if a.Op == ssa.OpToInt32 && a.Aux != ssa.ToInt32Exact && c.intOther[a.ID] == 0 {
			return false
		}
	}
	return true
}

// arithmeticOp's instructions leave R11 untouched. Their local branches
// join again inside the instruction and never exit to Go.
func arithmeticOp(v *ssa.Value) bool {
	switch v.Op {
	case ssa.OpHeapLoad, ssa.OpHeapStore, ssa.OpLoadSlot, ssa.OpBoxF64, ssa.OpNumberF64,
		ssa.OpBoolToI32, ssa.OpBoolToF64, ssa.OpNot, ssa.OpConstI32, ssa.OpConstF64, ssa.OpAndI32, ssa.OpOrI32,
		ssa.OpXorI32, ssa.OpAddI32, ssa.OpSubI32, ssa.OpMulI32,
		ssa.OpNotI32, ssa.OpShlI32, ssa.OpSarI32, ssa.OpShrU32,
		ssa.OpI32ToF64, ssa.OpU32ToF64, ssa.OpAddF64, ssa.OpSubF64,
		ssa.OpMulF64, ssa.OpDivF64, ssa.OpAbsF64, ssa.OpNegF64,
		ssa.OpTruthF64, ssa.OpSqrtF64, ssa.OpFroundF64, ssa.OpCmpF64:
		return true
	case ssa.OpToInt32:
		return v.Aux == ssa.ToInt32Exact
	}
	return false
}

// useCountRegister gives an arithmetic stretch CX in place of DX when
// none of its instructions needs CX as scratch. Its operations then
// leave both frame bases in place. Do this after allocation: a binary
// operation reads its second operand into CX only if it has no register.
func (sc *scanState) useCountRegister(pos []int) {
	c := sc.c
	for _, run := range c.stackRuns {
		c.stackFirst[run.first.Block.ID] = 0
	}
	kept := c.stackRuns[:0]
	for _, run := range c.stackRuns {
		b := run.first.Block
		first := sc.start[b.ID] + 1
		values := b.Values[pos[run.first.ID]-first : pos[run.last.ID]-first+1]
		if c.countRegisterFree(values) {
			for _, v := range values {
				if c.hasLoc[v.ID] && !isFloat(v) && c.locs[v.ID].reg == int(regStack) {
					c.setLoc(v, loc{reg: int(scratchC), spill: -1})
				}
			}
			continue
		}
		if c.stackFirst[b.ID] == 0 {
			c.stackFirst[b.ID] = int32(len(kept)) + 1
		}
		kept = append(kept, run)
	}
	c.stackRuns = kept
}

// countRegisterFree reports whether values compute in their own registers
// alone: 32-bit integer arithmetic of constants and operands in registers
// throughout, which needs neither a scratch register nor memory.
func (c *core) countRegisterFree(values []*ssa.Value) bool {
	for _, v := range values {
		if c.skipValue(v) {
			continue
		}
		switch v.Op {
		case ssa.OpConstI32, ssa.OpNotI32:
		case ssa.OpShlI32, ssa.OpSarI32, ssa.OpShrU32:
			if v.Args[1].Op != ssa.OpConstI32 {
				return false
			}
		case ssa.OpAndI32, ssa.OpOrI32, ssa.OpXorI32, ssa.OpAddI32, ssa.OpSubI32, ssa.OpMulI32:
			a, b := v.Args[0], v.Args[1]
			if b.Op == ssa.OpConstI32 || a.Op == ssa.OpConstI32 && v.Op != ssa.OpSubI32 {
				continue
			}
			if !c.hasLoc[b.ID] || c.locs[b.ID].reg < 0 || c.locs[b.ID].spill >= 0 || c.isLazy(b) {
				return false
			}
			// Multiplication may reverse its operands when the result
			// shares the second one's register.
			if v.Op == ssa.OpMulI32 && (!c.hasLoc[a.ID] || c.locs[a.ID].reg < 0 || c.locs[a.ID].spill >= 0 || c.isLazy(a)) {
				return false
			}
		default:
			return false
		}
	}
	return true
}
