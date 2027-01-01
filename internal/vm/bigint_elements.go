package vm

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// BigInt64Array's and BigUint64Array's elements, out of line as
// generic functions, which Go lays out after
// every function and closure of the package, each called where the call
// it stands for was.

// toBigIntOperandValue is toBigIntOperand's ToBigInt with its result left
// a Value: a BigInt an int64 holds stays held in the Value (shortBig),
// where toBigIntOperand makes a *BigInt of its own of one (Value.BigInt
// allocates it). A BigInt64Array's or a BigUint64Array's store, which
// needs only the result's low 64 bits (bigLow64), had made one at every
// element it stored.
func toBigIntOperandValue[_ any](r *Runtime, v Value) (Value, error) {
	if v.IsBigInt() {
		return v, nil
	}
	prim, err := r.toPrimitive(v, hintNumber)
	if err != nil {
		return Undefined, err
	}
	if prim.IsNumber() {
		return Undefined, r.throwTypeError("cannot convert a number to a BigInt")
	}
	return r.toBigIntValue(prim)
}

// pureBigCompare is pureCompare's ordering of two BigInts, which it asks for
// what is not two numbers: a comparator or a predicate over a BigInt64Array's
// elements -- a < b ? -1 : 1, x <= last -- had missed at every call, whose
// frame then costs twice what the comparison does. One on the heap, past what
// a Value holds, is ordered as well. It reports false for anything else, a
// BigInt beside a Number included, which the frame's comparison makes.
func pureBigCompare[_ any](r *Runtime, op bytecode.Op, a, b Value) (res, ok bool) {
	if !a.IsBigInt() || !b.IsBigInt() {
		return false, false
	}
	x, xok := r.bigInt64Val(a)
	y, yok := r.bigInt64Val(b)
	if !xok || !yok {
		x, y = int64(r.bigValCmp(a, b)), 0
	}
	switch op {
	case bytecode.OpLt:
		return x < y, true
	case bytecode.OpLe:
		return x <= y, true
	case bytecode.OpGt:
		return x > y, true
	case bytecode.OpGe:
		return x >= y, true
	}
	return false, false
}

// pureBigArith is an operator of two BigInts that an int64 holds, whose result
// one holds too, for the evaluators that answer a call without a frame
// (pureCallAt, regLeafRun): held in a Value or on the heap, where a BigInt64Array's
// elements past 50 bits are. It reports false for anything else, which the
// frame's operator makes: what throws and what takes more than a word.
//
//go:noinline
func pureBigArith[_ any](r *Runtime, op bytecode.Op, a, b Value) (Value, bool) {
	if !a.IsBigInt() || !b.IsBigInt() {
		return Undefined, false
	}
	x, ok := r.bigInt64Val(a)
	y, yok := r.bigInt64Val(b)
	if !ok || !yok {
		return Undefined, false
	}
	switch op {
	case bytecode.OpAdd, bytecode.OpSub, bytecode.OpMul, bytecode.OpDiv, bytecode.OpMod:
		if x, ok = int64Arith(op, x, y); !ok {
			return Undefined, false
		}
	case bytecode.OpBitAnd:
		x &= y
	case bytecode.OpBitOr:
		x |= y
	case bytecode.OpBitXor:
		x ^= y
	default:
		return Undefined, false
	}
	return r.shortBig(x), true
}
