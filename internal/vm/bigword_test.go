package vm

import (
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The operators of BigInts of a word at most (wordOp, wordBits), at the edges
// of what a value holds, of an int64 and of a word, against math/big's, and
// with a BigInt of two words on either side.
func TestBigWordOperators(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	var vals []*big.Int
	for _, s := range []string{
		"0", "1", "2", "3", "7", "63", "64", "65", "1000003",
		"562949953421311", "562949953421312", "562949953421313", // 2^49
		"9223372036854775807", "9223372036854775808", "9223372036854775809", // 2^63
		"1099511628211", "14695981039346656037", "88172645463325252",
		"18446744073709551615", "18446744073709551616", "340282366920938463463374607431768211455",
	} {
		n, _ := new(big.Int).SetString(s, 10)
		vals = append(vals, n)
		if n.Sign() != 0 {
			vals = append(vals, new(big.Int).Neg(n))
		}
	}
	value := func(n *big.Int) Value {
		var words []uint
		for _, w := range new(big.Int).Abs(n).Bits() {
			words = append(words, uint(w))
		}
		return r.bigOf(n.Sign() < 0, words)
	}
	type operator struct {
		name string
		op   bytecode.Op
		bits bool
		want func(z, x, y *big.Int) *big.Int // nil: not asked
	}
	shift := func(left bool) func(z, x, y *big.Int) *big.Int {
		return func(z, x, y *big.Int) *big.Int {
			n := new(big.Int).Set(y)
			if !left {
				n.Neg(n)
			}
			switch {
			case n.Cmp(big.NewInt(1000)) > 0:
				return nil
			case n.Sign() >= 0:
				return z.Lsh(x, uint(n.Int64()))
			case n.Cmp(big.NewInt(-1000)) < 0:
				return z.Rsh(x, 1000)
			}
			return z.Rsh(x, uint(-n.Int64()))
		}
	}
	divided := func(f func(z, x, y *big.Int) *big.Int) func(z, x, y *big.Int) *big.Int {
		return func(z, x, y *big.Int) *big.Int {
			if y.Sign() == 0 {
				return nil
			}
			return f(z, x, y)
		}
	}
	wrapped := 0
	for _, o := range []operator{
		{"+", bytecode.OpAdd, false, (*big.Int).Add},
		{"-", bytecode.OpSub, false, (*big.Int).Sub},
		{"*", bytecode.OpMul, false, (*big.Int).Mul},
		{"/", bytecode.OpDiv, false, divided((*big.Int).Quo)},
		{"%", bytecode.OpMod, false, divided((*big.Int).Rem)},
		{"&", bytecode.OpBitAnd, true, (*big.Int).And},
		{"|", bytecode.OpBitOr, true, (*big.Int).Or},
		{"^", bytecode.OpBitXor, true, (*big.Int).Xor},
		{"<<", bytecode.OpShl, true, shift(true)},
		{">>", bytecode.OpShr, true, shift(false)},
	} {
		for _, x := range vals {
			for _, y := range vals {
				want := o.want(new(big.Int), x, y)
				if want == nil {
					continue
				}
				fs := []func(op bytecode.Op, a, b Value) (Value, error){r.bigOp, r.arith}
				if o.bits {
					fs = []func(op bytecode.Op, a, b Value) (Value, error){r.bigBits, r.bitwise}
				}
				if o.op == bytecode.OpAdd {
					fs = append(fs, func(_ bytecode.Op, a, b Value) (Value, error) { return r.add(a, b) })
				}
				a, b := value(x), value(y)
				for i, f := range fs {
					v, err := f(o.op, a, b)
					if err != nil {
						t.Fatalf("%v %s %v: %v", x, o.name, y, err)
					}
					if got := bigValOf(r, v); got.Cmp(want) != 0 {
						t.Errorf("%v %s %v = %v by function %d, want %v", x, o.name, y, got, i, want)
					}
					if short := want.IsInt64() && want.Int64() >= -1<<49 && want.Int64() < 1<<49; v.isShortBig() != short {
						t.Errorf("%v %s %v by function %d: held in its value %v, want %v", x, o.name, y, i, v.isShortBig(), short)
					}
				}
				for _, n := range []uint{0, 1, 8, 32, 49, 50, 51, 63, 64} {
					for _, signed := range []bool{false, true} {
						v, ok := r.wrapShort(signed, Float(float64(n)), o.op, a, b)
						if !ok {
							continue
						}
						mod := new(big.Int).Lsh(big.NewInt(1), n)
						w := new(big.Int).Mod(want, mod)
						if signed && n != 0 && w.Bit(int(n)-1) != 0 {
							w.Sub(w, mod)
						}
						if got := bigValOf(r, v); got.Cmp(w) != 0 {
							t.Errorf("%v %s %v, of %d bits (signed %v), = %v, want %v", x, o.name, y, n, signed, got, w)
						}
						wrapped++
					}
				}
				if bigValOf(r, a).Cmp(x) != 0 || bigValOf(r, b).Cmp(y) != 0 {
					t.Fatalf("%v %s %v changed its operands", x, o.name, y)
				}
			}
		}
	}
	if wrapped < 10000 {
		t.Errorf("%d operators made at a width: the test tests little", wrapped)
	}
}

// A BigInt a value holds, one of a word and longer ones throw the same errors,
// whichever stands on which side: with a number, by a division by zero, by a
// negative power and by >>>.
func TestBigIntOperatorErrors(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		r := newTestRuntime(t, Config{}.withNative(native))
		const mix, zero = "TypeError: cannot mix BigInt and other types", "RangeError: division by zero"
		var src, want strings.Builder
		src.WriteString("function t(f) { try { return String(f()) } catch (e) { return String(e) } }\n[")
		ask := func(expr, answer string) {
			fmt.Fprintf(&src, "t((a, b) => %s), ", expr)
			want.WriteString(answer + "|")
		}
		bigs := []string{"3n", "-562949953421312n", "562949953421312n", "-18446744073709551615n", "18446744073709551616n", "-340282366920938463463374607431768211456n"}
		for _, a := range bigs {
			for _, op := range []string{"+", "-", "*", "/", "%", "**", "&", "|", "^", "<<", ">>"} {
				ask(fmt.Sprintf("(%s) %s 2", a, op), mix)
				if op != "**" {
					ask(fmt.Sprintf("2.5 %s %s", op, a), mix)
				}
			}
			ask(fmt.Sprintf("(%s) / 0n", a), zero)
			ask(fmt.Sprintf("(%s) %% 0n", a), zero)
			ask(fmt.Sprintf("(%s) ** -1n", a), "RangeError: a BigInt cannot be raised to a negative power")
			ask(fmt.Sprintf("(%s) >>> 1n", a), "TypeError: BigInt has no unsigned right shift")
		}
		src.WriteString("''].join('|')")
		v, err := r.Run(compileForTest(t, src.String()))
		if err != nil {
			t.Fatal(err)
		}
		got, wants := strings.Split(r.strGo(v.String()), "|"), strings.Split(want.String(), "|")
		asked := strings.Split(src.String(), "), t(")
		for i := range min(len(got), len(wants)) {
			if got[i] != wants[i] {
				t.Errorf("native %v: %.80s: %s, want %s", native, asked[min(i, len(asked)-1)], got[i], wants[i])
			}
		}
		if len(got) != len(wants) {
			t.Errorf("%d answers, want %d", len(got), len(wants))
		}
	}
}
