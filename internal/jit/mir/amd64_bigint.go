package mir

import (
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// BigInts of 64 bits (ssa's bigint.go): Uint64s from 0 to 2^64-1, boxed as
// 50-bit signed ShortBigInts or 1-limb HeapBigInts on the engine heap, and the
// words of BigInts' low 64 bits.

// bigUnboxU64 unboxes a tagged engine-heap BigInt in [0, 2^64-1] into v
// (ssa's OpBigUnboxU64).
func (c *compiler) bigUnboxU64(v *ssa.Value, guard guardTo) {
	c.heapBigUnboxU64(v, guard)
}

// bigLow extracts the low 64 bits of any engine-heap BigInt's two's
// complement into v (ssa's OpBigLow), guarding that it is a BigInt.
func (c *compiler) bigLow(v *ssa.Value, guard guardTo) {
	c.heapBigLow(v, guard)
}

// bigWord makes the words' operators of ssa's bigint.go, which exit
// nowhere, and the checked ones, which do; and reports whether v is one.
func (c *compiler) bigWord(v *ssa.Value, guard guardTo) bool {
	arg := func(i int) *ssa.Value { return v.Args[i] }
	into := func(x *ssa.Value) {
		if r := c.gpr(x, scratchA); r != scratchA {
			c.a.MovRR(scratchA, r)
		}
	}
	switch v.Op {
	case ssa.OpBigUnboxU64:
		c.bigUnboxU64(v, guard)
	case ssa.OpBigLow:
		c.bigLow(v, guard)
	case ssa.OpBigSign:
		x := c.gpr(arg(0), scratchA)
		c.a.Op(amd64.Test, x, x, true)
		guard.jump(amd64.CondS)
		c.setG(v, x)
	case ssa.OpAddW, ssa.OpSubW, ssa.OpAndW, ssa.OpOrW, ssa.OpXorW, ssa.OpAddU64, ssa.OpSubU64:
		into(arg(0))
		y := c.gpr(arg(1), scratchB)
		op := map[ssa.Op]amd64.ALU{ssa.OpAddW: amd64.Add, ssa.OpSubW: amd64.Sub, ssa.OpAndW: amd64.And, ssa.OpOrW: amd64.Or,
			ssa.OpXorW: amd64.Xor, ssa.OpAddU64: amd64.Add, ssa.OpSubU64: amd64.Sub}[v.Op]
		c.a.Op(op, scratchA, y, true)
		if v.Op == ssa.OpAddU64 || v.Op == ssa.OpSubU64 {
			// A carry or a borrow: past 0 to 2^64-1.
			guard.jump(amd64.CondB)
		}
		c.setG(v, scratchA)
	case ssa.OpMulW:
		into(arg(0))
		c.a.Imul(scratchA, c.gpr(arg(1), scratchB))
		c.setG(v, scratchA)
	case ssa.OpMulU64:
		// MUL writes RDX, the operands' base, kept in scratchC meanwhile:
		// the context holds the level's only past a call of Go (frameOut),
		// another level's before a native callee's first.
		into(arg(0))
		c.a.MovRR(scratchC, regStack)
		c.a.Mul(c.gpr(arg(1), scratchB))
		c.a.Op(amd64.Test, regStack, regStack, true)
		c.a.MovRR(regStack, scratchC)
		guard.jump(amd64.CondNE)
		c.setG(v, scratchA)
	case ssa.OpShlW, ssa.OpShrW, ssa.OpSarW:
		into(arg(0))
		if n := uint8(v.Index); n != 0 {
			op := map[ssa.Op]amd64.Shift{ssa.OpShlW: amd64.Shl, ssa.OpShrW: amd64.Shr, ssa.OpSarW: amd64.Sar}[v.Op]
			c.a.ShiftImm(op, scratchA, n, true)
		}
		c.setG(v, scratchA)
	case ssa.OpZextW, ssa.OpSextW:
		into(arg(0))
		if n := uint8(v.Index); n < 64 {
			back := amd64.Shr
			if v.Op == ssa.OpSextW {
				back = amd64.Sar
			}
			c.a.ShiftImm(amd64.Shl, scratchA, 64-n, true)
			c.a.ShiftImm(back, scratchA, 64-n, true)
		}
		c.setG(v, scratchA)
	case ssa.OpShlI64, ssa.OpShlU64:
		// Shifted back, it is what it was where no bit was lost.
		into(arg(0))
		if n := uint8(v.Index); n != 0 {
			back := amd64.Sar
			if v.Op == ssa.OpShlU64 {
				back = amd64.Shr
			}
			c.a.ShiftImm(amd64.Shl, scratchA, n, true)
			c.a.MovRR(scratchB, scratchA)
			c.a.ShiftImm(back, scratchB, n, true)
			c.a.Op(amd64.Cmp, scratchB, c.gpr(arg(0), scratchC), true)
			guard.jump(amd64.CondNE)
		}
		c.setG(v, scratchA)
	case ssa.OpDivI64, ssa.OpModI64, ssa.OpDivU64, ssa.OpModU64:
		c.bigDivide(v, guard)
	case ssa.OpPowI64:
		c.bigPower(v, guard)
	case ssa.OpBigOfF64:
		x := c.xmm(arg(0), xScratch0)
		c.a.Cvttsd2si(scratchA, x)
		c.a.Cvtsi2sd(xScratch2, scratchA, true)
		c.a.SSEOp(amd64.UcomiSD, xScratch2, x)
		guard.jump(amd64.CondNE)
		guard.jump(amd64.CondP)
		c.setG(v, scratchA)
	default:
		return false
	}
	return true
}

// bigDivide is a BigInt division or remainder of two Int64s or two
// Uint64s, which exits for a zero divisor, and a signed division for the
// most negative int64 over -1: the remainder of anything over -1 is 0,
// which IDIV would fault at. IDIV and DIV take RDX, the operands' base,
// kept in scratchB meanwhile, as divide32 keeps it: the context holds the
// level's only past a call of Go (frameOut), another level's before a
// native callee's first.
func (c *compiler) bigDivide(v *ssa.Value, guard guardTo) {
	signed := v.Op == ssa.OpDivI64 || v.Op == ssa.OpModI64
	mod := v.Op == ssa.OpModI64 || v.Op == ssa.OpModU64
	if y := c.gpr(v.Args[1], scratchC); y != scratchC {
		c.a.MovRR(scratchC, y)
	}
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	guard.jump(amd64.CondE)
	if r := c.gpr(v.Args[0], scratchA); r != scratchA {
		c.a.MovRR(scratchA, r)
	}
	minus, done := c.a.NewLabel(), c.a.NewLabel()
	if signed {
		c.a.OpImm(amd64.Cmp, scratchC, -1, true)
		c.a.Jcc(amd64.CondE, minus)
	}
	c.a.MovRR(scratchB, regStack)
	if signed {
		c.a.Cqo()
		c.a.Idiv(scratchC)
	} else {
		c.a.Op(amd64.Xor, regStack, regStack, false)
		c.a.Div(scratchC)
	}
	if mod {
		c.a.MovRR(scratchA, regStack)
	}
	c.a.MovRR(regStack, scratchB)
	if signed {
		c.a.Jmp(done)
		c.a.Bind(minus)
		if mod {
			c.a.Op(amd64.Xor, scratchA, scratchA, false)
		} else {
			// -x, which only the most negative int64 overflows.
			c.a.Op(amd64.Xor, scratchB, scratchB, false)
			c.a.Op(amd64.Sub, scratchB, scratchA, true)
			guard.jump(amd64.CondO)
			c.a.MovRR(scratchA, scratchB)
		}
		c.a.Bind(done)
	}
	c.setG(v, scratchA)
}

// bigPower is x ** y of two Int64s (ssa's OpPowI64), by squaring and
// multiplying, which exits for a negative exponent and for any product
// past the int64 range: a square past it is one only an exponent with a
// bit above makes, whose power is past it too, but for a base of -1, 0 or
// 1, whose squares are 1 and 0. The power in scratchA, the base in
// scratchB, the exponent in scratchC.
func (c *compiler) bigPower(v *ssa.Value, guard guardTo) {
	if y := c.gpr(v.Args[1], scratchC); y != scratchC {
		c.a.MovRR(scratchC, y)
	}
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	guard.jump(amd64.CondS)
	if x := c.gpr(v.Args[0], scratchB); x != scratchB {
		c.a.MovRR(scratchB, x)
	}
	c.movImm(scratchA, 1)
	loop, skip, square, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	// The exponent's low bit shifted out into the carry, the zero flag
	// whether bits are left.
	c.a.Bind(loop)
	c.a.ShiftImm(amd64.Shr, scratchC, 1, true)
	c.a.Jcc(amd64.CondAE, skip)
	c.a.Imul(scratchA, scratchB)
	guard.jump(amd64.CondO)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, done)
	c.a.Jmp(square)
	c.a.Bind(skip)
	c.a.Jcc(amd64.CondE, done)
	c.a.Bind(square)
	c.a.Imul(scratchB, scratchB)
	guard.jump(amd64.CondO)
	c.a.Jmp(loop)
	c.a.Bind(done)
	c.setG(v, scratchA)
}

// bigCmpCond is the condition an OpCmpI64 of operator op holds at, of
// Uint64s unsigned.
func bigCmpCond(op ir.Operator, unsigned bool) amd64.Cond {
	switch op {
	case ir.Le:
		if unsigned {
			return amd64.CondBE
		}
		return amd64.CondLE
	case ir.Gt:
		if unsigned {
			return amd64.CondA
		}
		return amd64.CondG
	case ir.Ge:
		if unsigned {
			return amd64.CondAE
		}
		return amd64.CondGE
	}
	if unsigned {
		return amd64.CondB
	}
	return amd64.CondL
}

// bigRebox boxes v's unboxed BigInt into its keep cell (ssa's OpBigBox) and
// returns its tagged 8-byte Value in scratchA. Emits the overflow path inline
// because exits are laid out after cold code.
func (c *compiler) bigRebox(v *ssa.Value) amd64.Reg {
	box := v.Args[1]
	c.heapBigBoxAt(box, true, false)
	return scratchA
}

// bigElemRead reads a BigInt64Array's or a BigUint64Array's element
// (ssa.OpBigElemRead), its Type's word: the view in its buffer, the key
// an integer below its length, as typedElement finds them, and the view's
// element type the one its Type reads; anything else fails.
func (c *compiler) bigElemRead(v *ssa.Value, fail guardTo) {
	c.typedClass(v.Args[0], fail)
	if c.enc.TypedEpoch == 0 {
		c.typedElement(v.Args[0], v.Args[1], false, fail, nil)
		return
	}
	kind := int32(abi.ElemBigInt64)
	if v.Type == ssa.Uint64 {
		kind = abi.ElemBigUint64
	}
	at := c.typedElementOf(v.Args[0], v.Args[1], false, kind, 3, fail, nil, fail)
	d := c.gdst(v)
	c.a.Load(d, scratchA, at)
	c.setG(v, d)
}

// bigElemWrite stores a BigInt's low 64 bits in a BigInt64Array's or a
// BigUint64Array's element (ssa.OpBigElemWrite): the view in its buffer,
// its bytes writable, the key an integer below its length, as
// typedElement finds them, and the view's element type the one Index
// names; anything else fails.
func (c *compiler) bigElemWrite(v *ssa.Value, fail guardTo) {
	c.typedClass(v.Args[0], fail)
	if c.enc.TypedEpoch == 0 {
		c.typedElement(v.Args[0], v.Args[1], true, fail, nil)
		return
	}
	kind := int32(abi.ElemBigInt64)
	if v.Index == 1 {
		kind = abi.ElemBigUint64
	}
	at := c.typedElementOf(v.Args[0], v.Args[1], true, kind, 3, fail, nil, fail)
	c.a.Store(scratchA, at, c.gpr(v.Args[2], scratchB))
}
