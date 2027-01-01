//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestBaselineBigIntThrows has baseline code's BigInt operators throw, in
// functions called by the handlers from callers of several depths: the
// error's message and stack are the interpreter's, idle and marking.
func TestBaselineBigIntThrows(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	baselineSameMarking(t, `
	var big = 2n ** 80n, huge = 1n << 1073741823n, out = {}, n = 0;
	function div(a, b) { return a / b }
	function mod(a, b) { return a % b }
	function mul(a, b) { return a * b }
	function add(a, b) { return a + b }
	function shl(a, b) { return a << b }
	function shr(a, b) { return a >> b }
	var ops = [div, mod, mul, add, shl, shr];
	var bad = [[big, 0n], [big, 0n], [huge, big], [huge, huge], [big, 1n << 40n], [big, -(1n << 40n)]];
	function one(k, a, b) { var pad = [k, k]; return ops[k](a, b) + BigInt(pad.length) }
	function two(k, a, b) { return one(k, a, b) }
	function three(k, a, b) { var x = k, y = x, z = y; return two(z, a, b) }
	var callers = [one, two, three];
	for (var i = 0; i < 3000; i++) {
		var k = i % 6, f = callers[i % 5 % 3], left = k > 1 && i % 50 > 5;
		try { f(k, i % 7 == 3 && !left ? bad[k][0] : big, i % 7 == 3 && !left ? bad[k][1] : 3n) }
		catch (e) { n++; out[e.message + e.stack] = (out[e.message + e.stack] || 0) + 1 }
	}
	n + JSON.stringify(out)`)
}

// TestBaselineBigIntLeft pins which operators nativeBLBig leaves to their
// handlers, at each bound: everything that may throw.
func TestBaselineBigIntLeft(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	big := func(src string) Value {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return keepValue(t, r, v)
	}
	left := func(op bytecode.Op, a, b Value) bool {
		switch op {
		case bytecode.OpDiv, bytecode.OpMod:
			return r.blBigLong(a, b) || blBigZero(b)
		case bytecode.OpShl, bytecode.OpShr:
			return r.blBigLong(a, b) || blBigShiftLeft(b)
		}
		return r.blBigLong(a, b)
	}
	words := func(n int) Value { return big(fmt.Sprintf("1n << %dn", 64*n-1)) }
	for _, c := range []struct {
		op   bytecode.Op
		a, b Value
		left bool
	}{
		{bytecode.OpDiv, words(2), big("0n"), true},
		{bytecode.OpMod, words(2), big("0n"), true},
		{bytecode.OpDiv, words(2), big("1n"), false},
		{bytecode.OpAdd, words(2), big("0n"), false},
		{bytecode.OpMul, words(128), words(127), false},
		{bytecode.OpMul, words(128), words(128), true},
		{bytecode.OpBitAnd, words(255), big("1n"), true},
		{bytecode.OpShl, words(2), big("32767n"), false},
		{bytecode.OpShl, words(2), big("32768n"), true},
		{bytecode.OpShr, words(2), big("-32768n"), false},
		{bytecode.OpShr, words(2), big("-32769n"), true},
		{bytecode.OpShl, words(2), big("2n ** 63n - 1n"), true},
		{bytecode.OpShl, words(2), big("-(2n ** 63n)"), true},
		{bytecode.OpShl, words(2), words(2), true},
	} {
		if got := left(c.op, c.a, c.b); got != c.left {
			t.Errorf("%v of %d and %d characters: left %v, want %v", c.op, len(r.ValueBigIntText(c.a)), len(r.ValueBigIntText(c.b)), got, c.left)
		}
	}
}
