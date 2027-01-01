package vm

import (
	"math/big"
	"math/bits"
	"math/rand/v2"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestShortOps pins wordOp and wordBits, the fast-path operators for
// ShortBigInt values (50-bit signed inline values), against math/big: of
// values about zero, the 50-bit range's edges, and at random, in either sign,
// and shifts by counts from -130 to 130 and the int64 range's ends; each
// result is inline when in [-2^49, 2^49-1] and heap-allocated otherwise.
func TestShortOps(t *testing.T) {
	t.Parallel()
	if bits.UintSize != 64 {
		t.Skip("the fast paths are a 64-bit machine's")
	}
	rt := newTestRuntime(t, Config{})
	rng := rand.New(rand.NewPCG(11, 12))
	var vals []*big.Int
	for _, u := range []uint64{0, 1, 2, 3, 1<<49 - 1, 1<<49 - 2, 1 << 48, 1<<48 - 1} {
		for _, neg := range []bool{false, true} {
			z := new(big.Int).SetUint64(u)
			if neg {
				z.Neg(z)
			}
			vals = append(vals, z)
		}
	}
	vals = append(vals, big.NewInt(shortBigMin))
	for range 40 {
		z := new(big.Int).SetUint64(rng.Uint64() >> uint(15+rng.IntN(49)))
		if rng.IntN(2) == 0 {
			z.Neg(z)
		}
		vals = append(vals, z)
	}
	check := func(what string, x, y *big.Int, got Value, want *big.Int) {
		t.Helper()
		wantShort := want.IsInt64() && want.Int64() >= shortBigMin && want.Int64() <= shortBigMax
		if gotI := bigValOf(rt, got); gotI.Cmp(want) != 0 || got.isShortBig() != wantShort {
			t.Fatalf("%v %s %v = %v (short %v, wantShort %v), want %v", x, what, y, gotI, got.isShortBig(), wantShort, want)
		}
	}
	for _, x := range vals {
		for _, y := range vals {
			a, b := valueOf(rt, x), valueOf(rt, y)
			for _, op := range []struct {
				op   bytecode.Op
				name string
				want func() *big.Int
			}{
				{bytecode.OpAdd, "+", func() *big.Int { return new(big.Int).Add(x, y) }},
				{bytecode.OpSub, "-", func() *big.Int { return new(big.Int).Sub(x, y) }},
				{bytecode.OpMul, "*", func() *big.Int { return new(big.Int).Mul(x, y) }},
				{bytecode.OpDiv, "/", func() *big.Int { return new(big.Int).Quo(x, y) }},
				{bytecode.OpMod, "%", func() *big.Int { return new(big.Int).Rem(x, y) }},
			} {
				if y.Sign() == 0 && (op.op == bytecode.OpDiv || op.op == bytecode.OpMod) {
					if _, ok := wordOf(rt, rt.wordOp, op.op, a, b); ok {
						t.Fatalf("%v %s 0 made", x, op.name)
					}
					continue
				}
				v, ok := wordOf(rt, rt.wordOp, op.op, a, b)
				if !ok {
					t.Fatalf("%v %s %v not made", x, op.name, y)
				}
				check(op.name, x, y, v, op.want())
			}
			for _, op := range []struct {
				op   bytecode.Op
				name string
				want *big.Int
			}{
				{bytecode.OpBitAnd, "&", new(big.Int).And(x, y)},
				{bytecode.OpBitOr, "|", new(big.Int).Or(x, y)},
				{bytecode.OpBitXor, "^", new(big.Int).Xor(x, y)},
			} {
				v, _ := wordOf(rt, rt.wordBits, op.op, a, b)
				check(op.name, x, y, v, op.want)
			}
		}
		counts := []int64{shortBigMin, shortBigMax, -(1 << 48)}
		for s := int64(-130); s <= 130; s++ {
			counts = append(counts, s)
		}
		for _, s := range counts {
			a, b := valueOf(rt, x), rt.shortBig(s)
			for _, left := range []bool{true, false} {
				op, name := bytecode.OpShl, "<<"
				if !left {
					op, name = bytecode.OpShr, ">>"
				}
				v, ok := wordOf(rt, rt.wordBits, op, a, b)
				// x << s is x >> -s; a shift left of 64 or more is bigBits'.
				effLeft, mag := left, uint64(s)
				if s < 0 {
					effLeft, mag = !effLeft, -mag
				}
				if !ok {
					if !effLeft || mag < 64 {
						t.Fatalf("%v %s %d not made", x, name, s)
					}
					continue
				}
				var want *big.Int
				if effLeft {
					want = new(big.Int).Lsh(x, uint(mag))
				} else {
					want = new(big.Int).Rsh(x, uint(min(mag, 1000)))
				}
				check(name, x, big.NewInt(s), v, want)
			}
		}
	}
}

// wordOf is f, an operator of signs and magnitudes, of a and b.
func wordOf(r *Runtime, f func(bytecode.Op, bool, uint64, bool, uint64) (Value, bool), op bytecode.Op, a, b Value) (Value, bool) {
	an, x, _ := r.bigWord(a)
	bn, y, _ := r.bigWord(b)
	return f(op, an, x, bn, y)
}
