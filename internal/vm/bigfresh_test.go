package vm

import (
	"fmt"
	"math/bits"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// bigSameOperators are operators of a BigInt x whose result is x again, the
// right operand of each given x, and the function it calls.
var bigSameOperators = []struct {
	name  string
	op    bytecode.Op
	right string
}{
	{"add", bytecode.OpAdd, "0n"},
	{"sub", bytecode.OpSub, "0n"},
	{"mul", bytecode.OpMul, "1n"},
	{"div", bytecode.OpDiv, "1n"},
	{"mod", bytecode.OpMod, "1n << 20000n"},
	{"pow", bytecode.OpPow, "1n"},
	{"and", bytecode.OpBitAnd, "-1n"},
	{"or", bytecode.OpBitOr, "0n"},
	{"xor", bytecode.OpBitXor, "0n"},
	{"shl", bytecode.OpShl, "0n"},
	{"shr", bytecode.OpShr, "0n"},
}

var bigOperatorSigns = map[bytecode.Op]string{
	bytecode.OpAdd: "+", bytecode.OpSub: "-", bytecode.OpMul: "*", bytecode.OpDiv: "/", bytecode.OpMod: "%", bytecode.OpPow: "**",
	bytecode.OpBitAnd: "&", bytecode.OpBitOr: "|", bytecode.OpBitXor: "^", bytecode.OpShl: "<<", bytecode.OpShr: ">>",
}

// bigSameValues are BigInts on the heap: of two words, which no list keeps,
// of three and more, which one does, and of bignum.Long and more.
var bigSameValues = []string{
	"2n ** 64n", "3n ** 60n", "-(3n ** 60n)", "2n ** 128n", "3n ** 100n", "-(3n ** 100n)", "(1n << 1000n) + 7n", "-(1n << 2100n)",
	"7n ** 1400n", "(1n << 17000n) - 1n",
}

// An operator of BigInts makes a value of its own, even one equal to an
// operand: what bigRelease, regBigRelease and the JIT's leaf give back is
// what an operator made, on the word of its marks that nothing else holds
// it, and an operand something else does.
func TestBigOperatorsMakeTheirOwn(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	eval := func(src string) Value {
		v, err := r.Run(compileForTest(t, "("+src+")"))
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		return keepValue(t, r, v)
	}
	apart := func(what string, v Value, err error, x, y Value) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", what, err)
			return
		}
		if !v.isHeapBig() || v == x || v == y {
			t.Errorf("%s: its result is an operand, or none on the heap", what)
		}
	}
	for _, src := range bigSameValues {
		x := eval(src)
		if !x.isHeapBig() {
			t.Fatalf("%s is not on the heap", src)
		}
		for _, o := range bigSameOperators {
			y := eval(o.right)
			what := fmt.Sprintf("%s %s", src, o.name)
			operate := func(x, y Value) (Value, error) {
				switch o.op {
				case bytecode.OpAdd:
					return r.add(x, y)
				case bytecode.OpSub, bytecode.OpMul:
					return r.arith(o.op, x, y)
				}
				return r.regBinary(o.op, x, y)
			}
			v, err := operate(x, y)
			apart(what, v, err, x, y)
			switch o.op {
			case bytecode.OpAdd, bytecode.OpMul, bytecode.OpBitAnd, bytecode.OpBitOr, bytecode.OpBitXor:
				v, err = operate(y, x)
				apart(what+", from the right", v, err, x, y)
			}
		}
	}
}

// The same of the operators as code runs them, each result an operand
// given back or a local's own value: the operand they were made of keeps
// its digits, by either interpreter and in native code, whose leaf makes
// operators of its own. BigInt.asIntN to a width the value fits, and
// BigInt of a BigInt, do return their argument: calls, whose results no
// mark says are nothing else's.
func TestBigOperandsKeepTheirDigits(t *testing.T) {
	t.Parallel()
	if bits.UintSize != 64 {
		t.Skip("no BigInt is given back on a 32-bit machine")
	}
	var src strings.Builder
	var names []string
	add := func(name, same string) {
		// The value taken as an operand; kept by a local that holds its
		// values alone, and given back as the local takes the next.
		fmt.Fprintf(&src, "function %s_operand(p, y) { let s = 0n; for (let i = 0; i < 4; i++) s = s + (%s) * 3n; return s + 0n }\n", name, same)
		fmt.Fprintf(&src, "function %s_local(p, y) { let s = %s; for (let i = 0; i < 4; i++) { s = s + 1n; s = %s; s = s - 1n } return s + 0n }\n", name, same, same)
		names = append(names, name)
	}
	for _, o := range bigSameOperators {
		add(o.name, "p "+bigOperatorSigns[o.op]+" y")
	}
	add("asIntN", "BigInt.asIntN(30000, p)")
	add("BigInt", "BigInt(p)")
	src.WriteString("const rights = {")
	for _, o := range bigSameOperators {
		fmt.Fprintf(&src, "%s: %s, ", o.name, o.right)
	}
	src.WriteString("asIntN: 0n, BigInt: 0n };\n")
	// Blocks of p's room are taken, by results as long, after each call.
	fmt.Fprintf(&src, `
		const values = [%s], names = ["%s"];
		let taken;
		function check(name, rounds) {
			const operand = globalThis[name + "_operand"], local = globalThis[name + "_local"], y = rights[name];
			for (const v of values) for (let i = 0; i < rounds; i++) {
				const p = v ^ 1n, text = p.toString(16);
				const a = operand(p, y);
				taken = [p ^ 2n, p ^ 8n, p ^ 32n, p ^ 128n, p + 1n, p * 3n];
				if (p.toString(16) !== text || a !== p * 12n) return name + "_operand of " + v.toString(16).slice(0, 20);
				const b = local(p, y);
				taken = [p ^ 2n, p ^ 8n, p ^ 32n, p ^ 128n, p + 1n, p * 3n];
				if (p.toString(16) !== text || b !== p - 1n) return name + "_local of " + v.toString(16).slice(0, 20);
			}
			return "";
		}`, strings.Join(bigSameValues, ", "), strings.Join(names, `", "`))
	for _, mode := range []struct {
		name   string
		cfg    Config
		rounds int
	}{
		{"native", nativeConfig(true), 3},
		{"table", nativeConfig(false), 3},
		{"jit", Config{JIT: true}, 60},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, mode.cfg)
			defer r.Close()
			if _, err := r.Run(compileForTest(t, src.String())); err != nil {
				t.Fatal(err)
			}
			for _, name := range names {
				v, err := r.Run(compileForTest(t, fmt.Sprintf("check(%q, %d)", name, mode.rounds)))
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if got := r.strGo(v.String()); got != "" {
					t.Errorf("%s: its operand changed, or its answer is wrong", got)
				}
			}
		})
	}
}
