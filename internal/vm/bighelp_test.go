package vm

import "math/big"

// math/big is the tests' oracle of BigInts, which the VM's code makes by
// bignum's.

// bigIntOf is b's value as a big.Int.
func bigIntOf(r *Runtime, b BigInt) *big.Int {
	neg, w := r.bigIntParts(b)
	z := new(big.Int)
	for i := len(w) - 1; i >= 0; i-- {
		z.Lsh(z, uint(bitsPerWord))
		z.Or(z, new(big.Int).SetUint64(uint64(w[i])))
	}
	if neg {
		z.Neg(z)
	}
	return z
}

// bigValOf is a BigInt Value as a big.Int.
func bigValOf(r *Runtime, v Value) *big.Int {
	if v.isShortBig() {
		return big.NewInt(v.int64Big())
	}
	return bigIntOf(r, v.heapBigInt())
}

// blockOf is a heap BigInt of z's value allocated on r's engine heap.
func blockOf(r *Runtime, z *big.Int) BigInt {
	w := z.Bits()
	b, ws := r.newBigWords(len(w), z.Sign() < 0)
	for i, d := range w {
		ws[i] = uint(d)
	}
	return b
}

// valueOf is z as a Value: held inline in the 50-bit signed ShortBigInt range,
// otherwise allocated on r's engine heap.
func valueOf(r *Runtime, z *big.Int) Value {
	if z.IsInt64() {
		if n := z.Int64(); n >= shortBigMin && n <= shortBigMax {
			return shortBigConst(n)
		}
	}
	return heapBig(blockOf(r, z))
}
