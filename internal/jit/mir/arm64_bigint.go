package mir

import (
	"math"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// BigInts of 64 bits, as amd64's (amd64_bigint.go).

// tmpBig is the encoder's temporary, X27, which a product's check holds
// a word in between instructions that make no use of it.
const tmpBig = arm64.X27

// bigUnboxU64 unboxes a tagged engine-heap BigInt in [0, 2^64-1] into v.
func (c *a64Compiler) bigUnboxU64(v *ssa.Value, guard a64Guard) {
	c.heapBigUnboxU64(v, guard)
}

// bigLow extracts the low 64 bits of any engine-heap BigInt's two's
// complement into v.
func (c *a64Compiler) bigLow(v *ssa.Value, guard a64Guard) {
	c.heapBigLow(v, guard)
}

// bigWord is amd64's.
func (c *a64Compiler) bigWord(v *ssa.Value, guard a64Guard) bool {
	arg := func(i int) *ssa.Value { return v.Args[i] }
	switch v.Op {
	case ssa.OpBigUnboxU64:
		c.bigUnboxU64(v, guard)
	case ssa.OpBigLow:
		c.bigLow(v, guard)
	case ssa.OpBigSign:
		x := c.gpr(arg(0), a64A)
		c.a.CmpImm(x, 0, true)
		guard.jump(arm64.MI)
		c.setG(v, x)
	case ssa.OpAddW, ssa.OpSubW, ssa.OpAndW, ssa.OpOrW, ssa.OpXorW, ssa.OpAddU64, ssa.OpSubU64:
		op := map[ssa.Op]arm64.ALU{ssa.OpAddW: arm64.Add, ssa.OpSubW: arm64.Sub, ssa.OpAndW: arm64.And, ssa.OpOrW: arm64.Orr,
			ssa.OpXorW: arm64.Eor, ssa.OpAddU64: arm64.Adds, ssa.OpSubU64: arm64.Subs}[v.Op]
		c.a.Op(op, a64A, c.gpr(arg(0), a64A), c.gpr(arg(1), a64B), true)
		switch v.Op {
		case ssa.OpAddU64:
			// A carry: past 2^64-1.
			guard.jump(arm64.HS)
		case ssa.OpSubU64:
			// A borrow: below 0.
			guard.jump(arm64.LO)
		}
		c.setG(v, a64A)
	case ssa.OpMulW:
		c.a.Mul(a64A, c.gpr(arg(0), a64A), c.gpr(arg(1), a64B))
		c.setG(v, a64A)
	case ssa.OpMulU64:
		x, y := c.gpr(arg(0), a64A), c.gpr(arg(1), a64B)
		c.a.Umulh(a64C, x, y)
		c.a.Mul(a64A, x, y)
		c.a.CmpImm(a64C, 0, true)
		guard.jump(arm64.NE)
		c.setG(v, a64A)
	case ssa.OpShlW, ssa.OpShrW, ssa.OpSarW:
		x := c.gpr(arg(0), a64A)
		if n := uint8(v.Index); n != 0 {
			op := map[ssa.Op]arm64.Shift{ssa.OpShlW: arm64.Lsl, ssa.OpShrW: arm64.Lsr, ssa.OpSarW: arm64.Asr}[v.Op]
			c.a.ShiftImm(op, a64A, x, n, true)
			x = a64A
		}
		c.setG(v, x)
	case ssa.OpZextW, ssa.OpSextW:
		x := c.gpr(arg(0), a64A)
		if n := uint8(v.Index); n < 64 {
			back := arm64.Lsr
			if v.Op == ssa.OpSextW {
				back = arm64.Asr
			}
			c.a.ShiftImm(arm64.Lsl, a64A, x, 64-n, true)
			c.a.ShiftImm(back, a64A, a64A, 64-n, true)
			x = a64A
		}
		c.setG(v, x)
	case ssa.OpShlI64, ssa.OpShlU64:
		x := c.gpr(arg(0), a64C)
		if n := uint8(v.Index); n != 0 {
			back := arm64.Asr
			if v.Op == ssa.OpShlU64 {
				back = arm64.Lsr
			}
			c.a.ShiftImm(arm64.Lsl, a64A, x, n, true)
			c.a.ShiftImm(back, a64B, a64A, n, true)
			c.a.Cmp(a64B, x, true)
			guard.jump(arm64.NE)
			x = a64A
		}
		c.setG(v, x)
	case ssa.OpDivI64, ssa.OpModI64, ssa.OpDivU64, ssa.OpModU64:
		c.bigDivide(v, guard)
	case ssa.OpPowI64:
		c.bigPower(v, guard)
	case ssa.OpBigOfF64:
		x := c.fpr(arg(0), a64F0)
		c.a.Fcvtzs(a64A, x)
		c.a.Scvtf(a64F2, a64A, true)
		c.a.FCmp(a64F2, x)
		guard.jump(arm64.NE)
		guard.jump(arm64.VS)
		// 2^63 and past saturate to the largest int64, whose double is
		// 2^63: no double is that int64.
		c.movImm(a64B, math.MaxInt64)
		c.a.Cmp(a64A, a64B, true)
		guard.jump(arm64.EQ)
		c.setG(v, a64A)
	default:
		return false
	}
	return true
}

// bigDivide is amd64's. SDIV and UDIV fault at nothing: a zero divisor is
// guarded, and the most negative int64 over -1 is too, for a division.
func (c *a64Compiler) bigDivide(v *ssa.Value, guard a64Guard) {
	signed := v.Op == ssa.OpDivI64 || v.Op == ssa.OpModI64
	mod := v.Op == ssa.OpModI64 || v.Op == ssa.OpModU64
	x, y := c.gpr(v.Args[0], a64C), c.gpr(v.Args[1], a64B)
	c.a.CmpImm(y, 0, true)
	guard.jump(arm64.EQ)
	minus, done := c.a.NewLabel(), c.a.NewLabel()
	if signed {
		c.a.CmpImm(y, -1, true)
		c.a.BCond(arm64.EQ, minus)
		c.a.Sdiv(a64A, x, y)
	} else {
		c.a.Udiv(a64A, x, y)
	}
	if mod {
		c.a.Msub(a64A, a64A, y, x)
	}
	if signed {
		c.a.B(done)
		c.a.Bind(minus)
		if mod {
			c.movImm(a64A, 0)
		} else {
			// -x, which only the most negative int64 overflows.
			c.a.Op(arm64.Subs, a64A, arm64.ZR, x, true)
			guard.jump(arm64.VS)
		}
		c.a.Bind(done)
	}
	c.setG(v, a64A)
}

// bigPower is amd64's, a product's range checked as OpMulI64's is: the
// power in A, the base in B, the exponent in C, D the scratch.
func (c *a64Compiler) bigPower(v *ssa.Value, guard a64Guard) {
	if y := c.gpr(v.Args[1], a64C); y != a64C {
		c.a.MovRR(a64C, y)
	}
	c.a.CmpImm(a64C, 0, true)
	guard.jump(arm64.LT)
	if x := c.gpr(v.Args[0], a64B); x != a64B {
		c.a.MovRR(a64B, x)
	}
	c.movImm(a64A, 1)
	loop, skip, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	// The product of n and m into n, guarded to be in the range.
	mul := func(n, m arm64.Reg) {
		c.a.Smulh(a64D, n, m)
		c.a.Mul(n, n, m)
		c.a.ShiftImm(arm64.Asr, tmpBig, n, 63, true)
		c.a.Cmp(a64D, tmpBig, true)
		guard.jump(arm64.NE)
	}
	c.a.Bind(loop)
	c.movImm(a64D, 1)
	c.a.Tst(a64C, a64D, true)
	c.a.BCond(arm64.EQ, skip)
	mul(a64A, a64B)
	c.a.Bind(skip)
	c.a.ShiftImm(arm64.Lsr, a64C, a64C, 1, true)
	c.a.Cbz(a64C, done, true)
	mul(a64B, a64B)
	c.a.B(loop)
	c.a.Bind(done)
	c.setG(v, a64A)
}

// a64CmpCond is arm64's condition of an OpCmpI64 of operator op, of
// Uint64s unsigned.
func a64CmpCond(op ir.Operator, unsigned bool) arm64.Cond {
	switch op {
	case ir.Le:
		if unsigned {
			return arm64.LS
		}
		return arm64.LE
	case ir.Gt:
		if unsigned {
			return arm64.HI
		}
		return arm64.GT
	case ir.Ge:
		if unsigned {
			return arm64.HS
		}
		return arm64.GE
	}
	if unsigned {
		return arm64.LO
	}
	return arm64.LT
}

// bigRebox boxes v's unboxed BigInt into its keep cell and returns its
// tagged 8-byte Value in A.
func (c *a64Compiler) bigRebox(v *ssa.Value) arm64.Reg {
	box := v.Args[1]
	c.heapBigBoxAt(box, true, false)
	c.a.Load(a64A, c.kvr(), c.keepDisp(box.Index))
	return a64A
}

// bigElemRead reads a BigInt64Array's or a BigUint64Array's element, as
// amd64's.
func (c *a64Compiler) bigElemRead(v *ssa.Value, fail a64Guard) {
	c.typedClass(v.Args[0], fail)
	c.typedElement(v.Args[0], v.Args[1], false, false, fail, nil)
	kind := int64(abi.ElemBigInt64)
	if v.Type == ssa.Uint64 {
		kind = abi.ElemBigUint64
	}
	c.a.CmpImm(a64C, kind, false)
	fail.jump(arm64.NE)
	c.a.ShiftImm(arm64.Lsl, a64A, a64A, 3, true)
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	d := c.gdst(v)
	c.a.Load(d, a64A, 0)
	c.setG(v, d)
}

// bigElemWrite stores a BigInt's low 64 bits in a BigInt typed array's
// element, as amd64's.
func (c *a64Compiler) bigElemWrite(v *ssa.Value, fail a64Guard) {
	c.typedClass(v.Args[0], fail)
	c.typedElement(v.Args[0], v.Args[1], true, false, fail, nil)
	kind := int64(abi.ElemBigInt64)
	if v.Index == 1 {
		kind = abi.ElemBigUint64
	}
	c.a.CmpImm(a64C, kind, false)
	fail.jump(arm64.NE)
	c.a.ShiftImm(arm64.Lsl, a64A, a64A, 3, true)
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.Store(a64A, 0, c.gpr(v.Args[2], a64B))
}
