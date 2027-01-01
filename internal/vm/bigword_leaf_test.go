package vm

import (
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestFramelessBigWords: the BigInt operators and orderings of the evaluators
// that answer a call without a frame give what BigInts are, held in a Value, in a
// word of the heap or in more, and leave to the frame what an int64 does not hold.
func TestFramelessBigWords(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	t.Cleanup(r.Close)
	var nums []*big.Int
	for _, s := range []string{"0", "1", "7", "562949953421311", "562949953421312", "562949953421313", "1125899906842624", "4611686018427387904",
		"9223372036854775807", "9223372036854775808", "9223372036854775809", "18446744073709551615", "18446744073709551616", "1180591620717411303424"} {
		n, _ := new(big.Int).SetString(s, 10)
		nums = append(nums, n, new(big.Int).Neg(n))
	}
	value := func(n *big.Int) Value {
		v, ok, err := r.parseBigIntVal(n.String(), nil)
		if err != nil || !ok {
			t.Fatal(n, ok, err)
		}
		return v
	}
	ops := []struct {
		op bytecode.Op
		do func(z, x, y *big.Int) *big.Int
	}{
		{bytecode.OpAdd, (*big.Int).Add}, {bytecode.OpSub, (*big.Int).Sub}, {bytecode.OpMul, (*big.Int).Mul}, {bytecode.OpDiv, (*big.Int).Quo},
		{bytecode.OpMod, (*big.Int).Rem}, {bytecode.OpBitAnd, (*big.Int).And}, {bytecode.OpBitOr, (*big.Int).Or}, {bytecode.OpBitXor, (*big.Int).Xor},
	}
	for _, x := range nums {
		a := value(x)
		if n, ok := r.bigInt64Val(a); ok != x.IsInt64() || ok && n != x.Int64() {
			t.Errorf("bigInt64Val(%v) = %d, %v", x, n, ok)
		}
		for _, y := range nums {
			b := value(y)
			c := x.Cmp(y)
			for op, want := range map[bytecode.Op]bool{bytecode.OpLt: c < 0, bytecode.OpLe: c <= 0, bytecode.OpGt: c > 0, bytecode.OpGe: c >= 0,
				bytecode.OpStrictEq: c == 0, bytecode.OpStrictNe: c != 0, bytecode.OpEq: c == 0, bytecode.OpNe: c != 0} {
				if got, ok := r.pureCompare(op, a, b); !ok || got != want {
					t.Errorf("%v %v %v: %v, %v; want %v", x, op, y, got, ok, want)
				}
			}
			for _, o := range ops {
				if y.Sign() == 0 && (o.op == bytecode.OpDiv || o.op == bytecode.OpMod) {
					if _, ok := pureBigArith[struct{}](r, o.op, a, b); ok {
						t.Errorf("%v %v 0 answered without a frame", x, o.op)
					}
					continue
				}
				want := o.do(new(big.Int), x, y)
				v, ok := pureBigArith[struct{}](r, o.op, a, b)
				if fits := x.IsInt64() && y.IsInt64() && want.IsInt64(); ok != fits {
					t.Errorf("%v %v %v answered without a frame: %v, want %v", x, o.op, y, ok, fits)
				} else if ok && r.bigValText(v, 10) != want.String() {
					t.Errorf("%v %v %v = %s, want %v", x, o.op, y, r.bigValText(v, 10), want)
				}
			}
		}
	}
	for _, c := range [][2]Value{{Int(1), shortBigConst(1)}, {shortBigConst(1), Int(1)}, {shortBigConst(1), Undefined}, {Str(emptyString), shortBigConst(1)}} {
		if _, ok := pureBigArith[struct{}](r, bytecode.OpAdd, c[0], c[1]); ok {
			t.Errorf("%v + %v answered without a frame", c[0], c[1])
		}
		if _, ok := r.pureCompare(bytecode.OpLt, c[0], c[1]); ok {
			t.Errorf("%v < %v answered without a frame", c[0], c[1])
		}
	}
}

// TestCallbacksOfBigWordsFrameless: a built-in's callback that compares or adds
// BigInts past the 50 bits a Value holds is answered without a frame, as one of
// smaller BigInts is, with the JIT too, which keeps such a callback ready from one
// call to the next. Given up on, each call made a frame, in a runtime with the
// JIT by way of callDirect: 1,660 instructions for an element of findLast's, against
// 520. Without the JIT the native handlers' frame costs less than regLeafRun does
// with such BigInts, and has them.
func TestCallbacksOfBigWordsFrameless(t *testing.T) {
	t.Parallel()
	const src = `
var a = BigInt64Array.from({ length: 100 }, (_, i) => BigInt(i) * 0x123456789abcdn - 0x7000000000000n), low = a[0], last = a[99];
var f = CALLBACK;
function run() { return String(METHOD) }`
	for i, c := range []struct {
		callback, method, want string
		straight               bool // regLeafRun's
	}{
		{"x => x < low", "a.findLast(f)", "undefined", false},
		{"(x, y) => x < y ? 1 : -1", "a.toSorted(f)[0]", "29735016539713607", false},
		{"(m, x) => x - low", "a.reduceRight(f, 0n)", "0", false},
		{"(m, x) => x - m", "a.reduceRight(f, 0n)", "-16012798675095050", true},
		{"x => (x & 1n) === 5n", "a.findLastIndex(f)", "-1", false},
	} {
		for _, jit := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/jit=%v", i, jit), func(t *testing.T) {
				t.Parallel()
				if jit && !jitBuilt {
					t.Skip("no JIT")
				}
				r := newTestRuntime(t, Config{JIT: jit})
				t.Cleanup(r.Close)
				run := func(src string) Value {
					t.Helper()
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatal(err)
					}
					return v
				}
				run(strings.NewReplacer("CALLBACK", c.callback, "METHOD", c.method).Replace(src))
				for range 20 {
					if got := r.strGo(run("run()").String()); got != c.want {
						t.Fatalf("%s with %s = %s, want %s", c.method, c.callback, got, c.want)
					}
				}
				f := run("f")
				frame := c.straight && !jit && regNativeBuilt && r.runNative
				if cl := r.objFn(f.Object()).closure; (cl.pureMiss != 0) != frame {
					t.Errorf("%s given up on %d times, want that: %v", c.callback, cl.pureMiss, frame)
				}
				if !regNativeBuilt || !r.runNative {
					return
				}
				cb := r.regCallbackOf(f, Undefined)
				if cb == nil {
					t.Fatalf("%s is not kept from one call to the next", c.callback)
				}
				cb.end()
			})
		}
	}
}

// TestLeafGoesOnWithBigInts: a short straight body that meets BigInts part of the
// way (regLeafRun) is finished without a frame (regLeafBig), what it does with
// numbers before and after among it, and stores to captured variables once, when it
// returns; one that cannot be leaves all to its frame, which throws, as does one of a
// BigInt past 50 bits where the native handlers have the frame.
func TestLeafGoesOnWithBigInts(t *testing.T) {
	t.Parallel()
	for i, c := range []struct {
		body, a, b, c, want string
		givenUp, past       bool // past: an operand is past 50 bits
	}{
		{"(a, b) => a + b", "2n", "3n", "0", "5/0", false, false},
		{"(a, b) => a - b", "2n", "3n", "0", "-1/0", false, false},
		{"(a, b) => a * b", "-2n", "3n", "0", "-6/0", false, false},
		// Past 50 bits, and past an int64.
		{"(a, b) => a + b", "562949953421311n", "1n", "0", "562949953421312/0", false, false},
		{"(a, b) => a - b", "-562949953421312n", "1n", "0", "-562949953421313/0", false, false},
		{"(a, b) => a + b", "9223372036854775806n", "1n", "0", "9223372036854775807/0", false, true},
		{"(a, b) => a + b", "9223372036854775807n", "1n", "0", "9223372036854775808/0", true, false},
		// More of the body after it, and a store.
		{"(a, b) => (a + b) * c", "2n", "3n", "4n", "20/0", false, false},
		{"(a, b) => a * 2 - b * c", "2", "3", "4", "-8/0", false, false},
		{"(a, b) => { s = a + b }", "2n", "3n", "4", "undefined/5", false, false},
		{"(a, b) => { s = a * b }", "2n", "3n", "4", "undefined/6", false, false},
		// Given up on after the first of its operators.
		{"(a, b) => (a + b) * c", "2n", "3n", "4", "TypeError/0", true, false},
		{"(a, b) => (a + b) + c", "2n", "3n", "'x'", "5x/0", true, false},
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			// With no stress of collections: where one is due the call goes to a
			// frame, and the leaf, not tried, gives nothing up.
			r := newTestRuntime(t, Config{test: &testConfig{heapSteps: &heap.StepMode{}, heapChecks: &heap.Checks{Poison: true}}})
			t.Cleanup(r.Close)
			run := func(src string) Value {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			run(strings.NewReplacer("BODY", c.body, "FIRST", c.a, "SECOND", c.b, "THIRD", c.c).Replace(`
var f, get;
(function () { var s = 0, c = THIRD; f = BODY; get = () => { var v = s; s = 0; return v } })();
// By a built-in: a call of the script's own is native.
function once() { var v; try { v = [SECOND].reduceRight(f, FIRST) } catch (e) { v = e.name } return v + "/" + get() }`))
			for range 5 {
				if got := r.strGo(run("once()").String()); got != c.want {
					t.Fatalf("%s of %s, %s, %s: %s, want %s", c.body, c.a, c.b, c.c, got, c.want)
				}
			}
			cl := r.objFn(run("f").Object()).closure
			if cl.reg == nil || cl.reg.leaf != regLeafCode {
				t.Fatalf("%s is no body regLeafRun runs", c.body)
			}
			if want := c.givenUp || c.past && regNativeBuilt && r.runNative; (cl.pureMiss != 0) != want {
				t.Errorf("%s given up on %d times, want that: %v", c.body, cl.pureMiss, want)
			}
		})
	}
}
