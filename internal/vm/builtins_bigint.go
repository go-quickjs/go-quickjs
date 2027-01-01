package vm

import (
	intl "github.com/go-quickjs/go-intl"

	"math"
	"math/bits"

	"github.com/go-quickjs/go-quickjs/internal/bignum"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

func (r *Runtime) initBigIntBuiltins() {
	p := r.proto.bigint

	ctor := r.newCtor("BigInt", 1, p, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if rt.Constructing() {
			return Undefined, rt.throwTypeError("BigInt is not a constructor")
		}
		return rt.toBigIntValue(arg(args, 0))
	})
	r.objFn(ctor).mathOp = mathBigInt

	r.objFn(r.defMethod(ctor, "asIntN", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.bigIntAsN(args, true)
	})).mathOp = mathAsIntN
	r.objFn(r.defMethod(ctor, "asUintN", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.bigIntAsN(args, false)
	})).mathOp = mathAsUintN

	r.defMethod(p, "toString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v, err := rt.thisBigIntValue(this, "BigInt.prototype.toString")
		if err != nil {
			return Undefined, err
		}
		radix := 10
		if rv := arg(args, 0); !rv.IsUndefined() {
			n, err := rt.toInteger(rv)
			if err != nil {
				return Undefined, err
			}
			if n < 2 || n > 36 {
				return Undefined, rt.throwRangeError("the radix must be between 2 and 36")
			}
			radix = int(n)
		}
		str, err := rt.bigStringOf(v, radix)
		if err != nil {
			return Undefined, err
		}
		return Str(str), nil
	})

	r.defMethod(p, "toLocaleString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v, err := rt.thisBigIntValue(this, "BigInt.prototype.toLocaleString")
		if err != nil {
			return Undefined, err
		}
		o, err := rt.numberOptionsFrom("BigInt.prototype.toLocaleString", args)
		if err != nil {
			return Undefined, err
		}
		return Str(rt.newString(o.nf.FormatDecimal(intl.ParseExactDecimal(rt.bigValText(v, 10))))), nil
	})

	r.defMethod(p, "valueOf", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.thisBigIntValue(this, "BigInt.prototype.valueOf")
	})

	r.defToStringTag(p, "BigInt")
}

func (r *Runtime) thisBigIntValue(this Value, name string) (Value, error) {
	if this.IsBigInt() {
		return this, nil
	}
	if this.IsObject() && r.objClass(this.Object()) == ClassBigIntWrapper {
		if b, ok := r.objData(this.Object()).(*bigIntBox); ok {
			return b.v, nil
		}
	}
	return Undefined, r.throwTypeError("%s called on an incompatible receiver", name)
}

func (r *Runtime) toBigIntValue(v Value) (Value, error) {
	prim, err := r.toPrimitive(v, hintNumber)
	if err != nil {
		return Undefined, err
	}
	switch {
	case prim.IsBigInt():
		return prim, nil
	case prim.IsNumber():
		n := prim.Number()
		if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
			return Undefined, r.throwRangeError("only an integer can be converted to a BigInt")
		}
		if n > -(1<<63) && n < 1<<63 {
			return r.shortBig(int64(n)), nil
		}
		mag, neg, _ := bignum.FromFloat64(n)
		return r.bigOf(neg, mag), nil
	case prim.IsString():
		bv, ok, err := r.strToBigInt(prim.String())
		if err != nil {
			return Undefined, err
		}
		if !ok {
			return Undefined, r.throwSyntaxError("cannot convert %q to a BigInt",
				r.messageText(prim.String()))
		}
		return bv, nil
	case prim.IsBool():
		if prim.BoolValue() {
			return shortBigConst(1), nil
		}
		return shortBigConst(0), nil
	}
	return Undefined, r.throwTypeError("cannot convert %s to a BigInt", r.describe(prim))
}

func (r *Runtime) messageText(s String) string {
	const max = 1000
	if r.strLen(s) <= max {
		return r.strGo(s)
	}
	end := max
	if c := r.strCharCodeAt(s, max-1); c >= 0xD800 && c < 0xDC00 {
		end--
	}
	return r.strGo(r.strSubstring(s, 0, end)) + "…"
}

func (r *Runtime) toBigIntOperandVal(v Value) (Value, error) {
	prim, err := r.toPrimitive(v, hintNumber)
	if err != nil {
		return Undefined, err
	}
	if prim.IsNumber() {
		return Undefined, r.throwTypeError("cannot convert a number to a BigInt")
	}
	return r.toBigIntValue(prim)
}

func (r *Runtime) toBigIntOperand(v Value) (BigInt, error) {
	out, err := r.toBigIntOperandVal(v)
	if err != nil {
		return 0, err
	}
	return r.valueBigInt(out), nil
}

const maxBigIntBits = 1 << 30

func (r *Runtime) throwBigIntSize() error {
	return r.throwRangeError("Maximum BigInt size exceeded")
}

func (r *Runtime) bigIntAsN(args []Value, signed bool) (Value, error) {
	bits, err := r.toIndex(arg(args, 0))
	if err != nil {
		return Undefined, err
	}
	v := arg(args, 1)
	if !v.IsBigInt() {
		v, err = r.toBigIntOperandVal(v)
		if err != nil {
			return Undefined, err
		}
	}
	if bits == 0 {
		return shortBigConst(0), nil
	}
	if bits <= 64 {
		return r.bigAsN64(v, uint(bits), signed), nil
	}
	if v.isShortBig() {
		if neg, _ := v.shortBigParts(); signed || !neg {
			return v, nil
		}
	}
	var buf bigScratch
	neg, x := r.bigParts(v, &buf)
	if err := r.bigWalked(len(x)); err != nil {
		return Undefined, err
	}
	if signed && int64(bignum.BitLen(x)) < bits || !signed && !neg && int64(bignum.BitLen(x)) <= bits {
		return v, nil
	}
	if bits > maxBigIntBits {
		return Undefined, r.throwBigIntSize()
	}
	m := make([]uint, (bits+bitsPerWord-1)/bitsPerWord)
	copy(m, x)
	u := lowBits(m, bits)
	if neg && len(u) != 0 {
		u = complementBits(m, u, bits)
	}
	if signed && bitAt(u, bits-1) {
		return r.bigOf(true, complementBits(make([]uint, len(m)), u, bits)), nil
	}
	return r.bigOf(false, u), nil
}

const bitsPerWord = int64(bits.UintSize)

func lowBits(m []uint, n int64) []uint {
	if r := n % bitsPerWord; r != 0 {
		m[len(m)-1] &= 1<<uint(r) - 1
	}
	return bignum.Norm(m)
}

func complementBits(z, u []uint, n int64) []uint {
	d := bignum.SubWord(make([]uint, len(u)), u, 1)
	for i := range z {
		var w uint
		if i < len(d) {
			w = d[i]
		}
		z[i] = ^w
	}
	return lowBits(z, n)
}

func bitAt(x []uint, n int64) bool {
	i := n / bitsPerWord
	return i < int64(len(x)) && x[i]>>uint(n%bitsPerWord)&1 != 0
}

func (r *Runtime) bigAsN64(v Value, bits uint, signed bool) Value {
	return r.asN64(r.bigLow64(v), bits, signed)
}

func (r *Runtime) bigAsNCall(signed bool, args []Value) (Value, bool) {
	if len(args) < 2 || !args[0].IsNumber() || !args[1].IsBigInt() {
		return Undefined, false
	}
	n := args[0].Number()
	if !(n >= 0 && n <= 64) || n != math.Trunc(n) {
		return Undefined, false
	}
	if n == 0 {
		return shortBigConst(0), true
	}
	return r.bigAsN64(args[1], uint(n), signed), true
}

func (r *Runtime) bigIntCall(args []Value) (Value, bool) {
	if len(args) == 0 {
		return Undefined, false
	}
	v := args[0]
	if v.IsBigInt() {
		return v, true
	}
	if n := v.Number(); v.IsNumber() && n > -(1<<63) && n < 1<<63 {
		if i := int64(n); float64(i) == n {
			return r.shortBig(i), true
		}
	}
	return Undefined, false
}

func (r *Runtime) bigLow64(v Value) uint64 {
	if v.isShortBig() {
		return v.shortBigLow()
	}
	if v.heapBigInt() == 0 {
		return 0
	}
	if bits.UintSize == 64 {
		b := r.heap.HeapBigInt(heap.Ref(v.heapBigInt()))
		u := *(*uint64)(b.Words())
		if b.Aux16&heap.BigNeg != 0 {
			u = -u
		}
		return u
	}
	neg, words := r.bigIntParts(v.heapBigInt())
	var u uint64
	if len(words) > 0 {
		u = uint64(words[0])
	}
	if bits.UintSize == 32 && len(words) > 1 {
		u |= uint64(words[1]) << 32
	}
	if neg {
		u = -u
	}
	return u
}

func (r *Runtime) shortArith(op bytecode.Op, a, b Value) (Value, bool) {
	if !a.isInt64Big() || !b.isInt64Big() {
		return Undefined, false
	}
	v, ok := int64Arith(op, a.int64Big(), b.int64Big())
	if !ok {
		return Undefined, false
	}
	return r.shortBig(v), true
}

// int64Arith is the arithmetic of two BigInts in the int64 range; it reports
// false where the result is not in it.
func int64Arith(op bytecode.Op, x, y int64) (int64, bool) {
	switch op {
	case bytecode.OpAdd:
		if s := x + y; (s^x)&(s^y) >= 0 {
			return s, true
		}
	case bytecode.OpSub:
		if s := x - y; (x^y)&(s^x) >= 0 {
			return s, true
		}
	case bytecode.OpMul:
		if p, ok := mulInt64(x, y); ok {
			return p, true
		}
	case bytecode.OpDiv:
		if y != 0 && (x != math.MinInt64 || y != -1) {
			return x / y, true
		}
	case bytecode.OpMod:
		if y != 0 {
			return x % y, true
		}
	case bytecode.OpPow:
		if y >= 0 {
			p, base := int64(1), x
			for ok := true; ; {
				if y&1 != 0 {
					if p, ok = mulInt64(p, base); !ok {
						break
					}
				}
				if y >>= 1; y == 0 {
					return p, true
				}
				if base, ok = mulInt64(base, base); !ok {
					break
				}
			}
		}
	}
	return 0, false
}

func mulInt64(x, y int64) (int64, bool) {
	ux, uy := uint64(x), uint64(y)
	if x < 0 {
		ux = -ux
	}
	if y < 0 {
		uy = -uy
	}
	hi, lo := bits.Mul64(ux, uy)
	if (x < 0) != (y < 0) {
		if hi != 0 || lo > 1<<63 {
			return 0, false
		}
		return -int64(lo), true
	}
	if hi != 0 || lo > math.MaxInt64 {
		return 0, false
	}
	return int64(lo), true
}

func (r *Runtime) shortBitwise(op bytecode.Op, a, b Value) (Value, bool) {
	if !a.isInt64Big() || !b.isInt64Big() {
		return Undefined, false
	}
	x, y := a.int64Big(), b.int64Big()
	switch op {
	case bytecode.OpBitAnd:
		return r.shortBig(x & y), true
	case bytecode.OpBitOr:
		return r.shortBig(x | y), true
	case bytecode.OpBitXor:
		return r.shortBig(x ^ y), true
	case bytecode.OpShl, bytecode.OpShr:
		left := op == bytecode.OpShl
		if y < 0 {
			if y == math.MinInt64 {
				return Undefined, false
			}
			y, left = -y, !left
		}
		if !left {
			return r.shortBig(x >> min(y, 63)), true
		}
		if x == 0 {
			return shortBigConst(0), true
		}
		if y < 63 {
			if s := x << y; s>>y == x {
				return r.shortBig(s), true
			}
		}
	}
	return Undefined, false
}

func (r *Runtime) bigNot(n Value) Value {
	if n.isInt64Big() {
		return r.shortBig(^n.int64Big())
	}
	var buf bigScratch
	neg, x := r.bigParts(n, &buf)
	z := make([]uint, len(x)+1)
	copy(z, x)
	return r.bigOf(bignum.Not(z, neg, z[:len(x)]))
}

func (r *Runtime) shortBinImm(op bytecode.Op, a, b Value) (Value, bool) {
	switch op {
	case bytecode.OpAdd, bytecode.OpSub, bytecode.OpMul:
		return r.shortArith(op, a, b)
	case bytecode.OpUShr:
		return Undefined, false
	}
	return r.shortBitwise(op, a, b)
}

func (r *Runtime) bigFromUint64(u uint64) Value {
	if u <= math.MaxInt64 {
		return r.shortBig(int64(u))
	}
	var w bigScratch
	if bits.UintSize == 64 {
		w[0] = uint(u)
	} else {
		w[0], w[len(w)-1] = uint(u), uint(u>>32)
	}
	return r.bigOf(false, w[:])
}
