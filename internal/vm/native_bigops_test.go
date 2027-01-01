//go:build amd64 || arm64

package vm

import (
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// bigOperators are the binary operators of BigInts the native handlers make
// (bigArith, bigBits, bigBin), each with math/big's.
var bigOperators = []struct {
	name string
	want func(z, x, y *big.Int) *big.Int // nil: an error, or an answer too long
}{
	{"+", (*big.Int).Add}, {"-", (*big.Int).Sub}, {"*", (*big.Int).Mul},
	{"/", func(z, x, y *big.Int) *big.Int {
		if y.Sign() == 0 {
			return nil
		}
		return z.Quo(x, y)
	}},
	{"%", func(z, x, y *big.Int) *big.Int {
		if y.Sign() == 0 {
			return nil
		}
		return z.Rem(x, y)
	}},
	{"&", (*big.Int).And}, {"|", (*big.Int).Or}, {"^", (*big.Int).Xor},
	{"<<", func(z, x, y *big.Int) *big.Int { return bigShift(z, x, y) }},
	{">>", func(z, x, y *big.Int) *big.Int { return bigShift(z, x, new(big.Int).Neg(y)) }},
}

// bigShift is x shifted to the left by n, or to the right by -n, and nil where
// it is longer than the engine makes in a test.
func bigShift(z, x, n *big.Int) *big.Int {
	switch {
	case n.IsInt64() && n.Int64() >= 0 && n.Int64() < 1000:
		return z.Lsh(x, uint(n.Int64()))
	case n.Sign() < 0:
		if n.Cmp(big.NewInt(-1000)) < 0 {
			return z.Rsh(x, 1000)
		}
		return z.Rsh(x, uint(-n.Int64()))
	}
	return nil
}

// TestRegNativeBigOperators runs every binary operator of BigInts but ** in
// the native handlers, in Go's and in the JIT, over the ends of what a Value
// holds, of the int64 range and of 64 bits, either way, and one past them,
// against math/big's.
func TestRegNativeBigOperators(t *testing.T) {
	t.Parallel()
	var vals []*big.Int
	for _, s := range []string{
		"0", "1", "2", "3", "10", "13", "62", "63", "64", "65", "4294967295", "4294967296",
		"562949953421311", "562949953421312", "562949953421313", // 2^49
		"1125899906842624",                                                  // 2^50
		"9223372036854775807", "9223372036854775808", "9223372036854775809", // 2^63
		"1099511628211", "14695981039346656037", "18446744073709551614",
		"18446744073709551615", "18446744073709551616", "340282366920938463463374607431768211455",
	} {
		n, _ := new(big.Int).SetString(s, 10)
		vals = append(vals, n)
		if n.Sign() != 0 {
			vals = append(vals, new(big.Int).Neg(n))
		}
	}
	var lits []string
	for _, v := range vals {
		lits = append(lits, v.String()+"n")
	}
	var src strings.Builder
	fmt.Fprintf(&src, "var vals = [%s], out = [];\n", strings.Join(lits, ", "))
	for _, o := range bigOperators {
		// A shift the engine refuses, or makes long, is not asked.
		skip := "false"
		switch o.name {
		case "<<":
			skip = "y > 999n"
		case ">>":
			skip = "y < -999n"
		}
		fmt.Fprintf(&src, `(function () {
	for (var i = 0; i < vals.length; i++) for (var j = 0; j < vals.length; j++) {
		var x = vals[i], y = vals[j], z;
		if (%s) { out.push("skipped"); continue }
		try { z = x %s y } catch (e) { z = e.name }
		out.push(String(z));
	}
})();
`, skip, o.name)
	}
	src.WriteString("out.join()")
	for name, cfg := range map[string]Config{
		"handlers": Config{}.withNative(true), "table": Config{}.withNative(false), "JIT": {JIT: true},
	} {
		if cfg.JIT && !jitBuilt {
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, cfg)
			got := strings.Split(stressRun(t, r, src.String()), ",")
			if want := len(bigOperators) * len(vals) * len(vals); len(got) != want {
				t.Fatalf("%d answers, want %d", len(got), want)
			}
			for _, o := range bigOperators {
				for _, x := range vals {
					for _, y := range vals {
						g := got[0]
						got = got[1:]
						if w := o.want(new(big.Int), x, y); w != nil && g != w.String() {
							t.Errorf("%v %s %v = %s, want %v", x, o.name, y, g, w)
						} else if w == nil && y.Sign() == 0 && g != "RangeError" {
							t.Errorf("%v %s %v = %s, want a RangeError", x, o.name, y, g)
						}
					}
				}
			}
		})
	}
}

// TestBigOperatorsAfterWarmth gives each operator a function of its own for
// every two ends of the ranges, run first on BigInts of the int64 range, or on
// ones from 2^63 to 2^64-1: what each tier has settled on then meets the ends,
// twice, and gives math/big's answers. With the JIT the functions are compiled
// by then, by the baseline tier alone or by the optimizing one.
func TestBigOperatorsAfterWarmth(t *testing.T) {
	t.Parallel()
	var ends []*big.Int
	for _, s := range []string{
		"0", "-1", "1", "63", "562949953421312", "-562949953421313", "9223372036854775807", "-9223372036854775808",
		"9223372036854775808", "-9223372036854775809", "18446744073709551615", "-18446744073709551615", "18446744073709551616",
	} {
		n, _ := new(big.Int).SetString(s, 10)
		ends = append(ends, n)
	}
	var src strings.Builder
	src.WriteString(`var out = [];
function t(f, a, b, x, y) {
	for (var i = 0; i < 40; i++) f(a, b);
	for (var i = 0; i < 2; i++) { var z; try { z = String(f(x, y)) } catch (e) { z = e.name } out.push(z) }
	f(a, b);
}
`)
	var want []string
	for _, o := range bigOperators {
		for _, warm := range []string{"-1234567n, 5n", "13835058055282163712n, 1n"} {
			for _, x := range ends {
				for _, y := range ends {
					w := o.want(new(big.Int), x, y)
					if w == nil && y.Sign() != 0 {
						continue // a shift too long
					}
					fmt.Fprintf(&src, "t((x, y) => x %s y, %s, %vn, %vn);\n", o.name, warm, x, y)
					if w == nil {
						want = append(want, fmt.Sprintf("%v %s %v = RangeError", x, o.name, y))
					} else {
						want = append(want, fmt.Sprintf("%v %s %v = %v", x, o.name, y, w))
					}
				}
			}
		}
	}
	src.WriteString("out.join()")
	for _, m := range append([]dueMode{{"table", Config{}, func(*testConfig) {}, false}}, dueModes...) {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			setTestSwitch(t, m.set)
			r := newTestRuntime(t, m.cfg.withNative(m.name != "table"))
			if m.cfg.JIT {
				r.SetJITWarmUp(1, 1)
				r.SetJITBackground(false)
			}
			got := strings.Split(stressRun(t, r, src.String()), ",")
			if len(got) != 2*len(want) {
				t.Fatalf("%d answers, want %d", len(got), 2*len(want))
			}
			for i, g := range got {
				w := want[i/2]
				if ask := w[:strings.LastIndex(w, " = ")]; ask+" = "+g != w {
					t.Errorf("%s = %s, asked %d times, want %s", ask, g, i%2+1, w)
				}
			}
			if n := bigEntries(r); m.cfg.JIT && m.name != "baseline" && n < uint64(len(want)) {
				countErrorf(t, "%d entries of optimized code for %d functions", n, len(want))
			}
		})
	}
}

// bigEntries is how often r has entered optimized code.
var bigEntries = func(r *Runtime) uint64 { return 0 }

// TestRegNativeBigOperatorsStay holds that the handlers make each operator
// themselves wherever they are to (bigArith, bigBits, bigBin): for operands of
// up to 64 bits, of either sign and on both sides of each range's end, whose
// answer is of up to 64 bits, factors and their product of the int64 range,
// and a shift's count from 0 to 63. Go makes none of them twice, and few once:
// for room on the heap, and, with the handlers that count for the JIT, the one
// that marks the operator's site (feedbackBigOps).
func TestRegNativeBigOperatorsStay(t *testing.T) {
	// Serial: counts the handlers' exits, which are the process's.
	nativeCounting(t)
	ops := map[string]bytecode.ROp{
		"+": bytecode.RAdd, "-": bytecode.RSub, "*": bytecode.RMul, "/": bytecode.RBin, "%": bytecode.RBin,
		"&": bytecode.RBitAnd, "|": bytecode.RBitOr, "^": bytecode.RBitXor, "<<": bytecode.RShl, ">>": bytecode.RShr,
	}
	var ends []*big.Int
	for _, s := range []string{
		"0", "1", "2", "7", "63", "64", "4294967296", "562949953421311", "562949953421312", "562949953421313",
		"9223372036854775807", "9223372036854775808", "9223372036854775809", "18446744073709551615",
	} {
		n, _ := new(big.Int).SetString(s, 10)
		ends = append(ends, n)
		if n.Sign() != 0 {
			ends = append(ends, new(big.Int).Neg(n))
		}
	}
	for _, o := range bigOperators {
		stays := func(x, y *big.Int) *big.Int {
			switch o.name {
			case "*":
				if !x.IsInt64() || !y.IsInt64() || !new(big.Int).Mul(x, y).IsInt64() {
					return nil
				}
			case "<<", ">>":
				if y.Sign() < 0 || y.Cmp(big.NewInt(63)) > 0 {
					return nil
				}
			}
			if w := o.want(new(big.Int), x, y); w != nil && w.BitLen() <= 64 {
				return w
			}
			return nil
		}
		var src strings.Builder
		fmt.Fprintf(&src, "function f(x, y) { return x %s y }\nfor (var i = 0; i < 20; i++) f(3n, 1n);\n", o.name)
		pairs := 0
		for _, x := range ends {
			for _, y := range ends {
				if w := stays(x, y); w != nil {
					fmt.Fprintf(&src, "told('%v and %v', f(%vn, %vn) === %vn && f(%vn, %vn) === %vn);\n", x, y, x, y, w, x, y, w)
					pairs++
				}
			}
		}
		if pairs < 80 {
			t.Errorf("%s: %d pairs asked", o.name, pairs)
		}
		for _, cfg := range []Config{{}, {JIT: true}} {
			if cfg.JIT && !jitBuilt {
				continue
			}
			for _, marking := range []bool{false, true} {
				nativeMarking(t, marking)
				r := newTestRuntime(t, cfg.withNative(true))
				r.SetJITWarmUp(0xffff, 0xffff)
				at := fmt.Sprintf("%s, JIT %v, marking %v", o.name, cfg.JIT, marking)
				var met, made int64
				asked := 0
				r.objSetOwnRaw(r.global, r.atoms.intern("told"), Obj(r.newNativeFunc("told", 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
					n := nativeExitOps(t)[ops[o.name]]
					if args[1] != True {
						t.Errorf("%s: another answer of %s", at, r.strGo(args[0].String()))
					}
					if asked > 0 {
						made += n - met
					}
					if asked > 0 && n-met > 1 {
						countErrorf(t, "%s: Go made %d of 2 of %s", at, n-met, r.strGo(args[0].String()))
					}
					asked, met = asked+1, n
					return Undefined, nil
				})), propWritable|propConfigurable)
				stressRun(t, r, src.String())
				if asked != pairs {
					t.Errorf("%s: %d of %d pairs asked", at, asked, pairs)
				}
				if made > nativeWarmExits {
					countErrorf(t, "%s: Go made %d of %d", at, made, 2*pairs)
				}
				r.Close()
			}
		}
	}
	nativeMarking(t, false)
}

// TestRegNativeBigOperatorsMix holds the same of a loop that mixes them, some
// of an operand the code names.
func TestRegNativeBigOperatorsMix(t *testing.T) {
	// Serial: counts the handlers' exits, which are the process's.
	const src = `
		function mix(x, n) {
			var s = 0n, m = 0xffffffffn
			for (var i = 0; i < n; i++) {
				x = (x ^ (x >> 7n)) & 0xffffffffffffffn
				x = x | 1n
				s = s + x % 10n - x / 1000000007n + ((x & m) << 5n)
				if (s < 0n) s = -5n / 3n + (s >> 1n)
			}
			return s
		}
		`
	nativeCheck(t, src+"mix(12345678901234567n, 9)", src+`
		var x = 88172645463325n, t = 0n
		for (var k = 0; k < 20; k++) t = t ^ mix(x + 1n, 50)
		String(t)`, bytecode.RBin, bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr)
}
