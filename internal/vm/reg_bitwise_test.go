package vm

import (
	"fmt"
	"testing"
)

// TestRegBitwiseToInt32 pins the bitwise operators' ToInt32 and ToUint32
// in both modes, fast path and slow: fractions, numbers past 2^31 and
// 2^32, -0, numbers near 2^63 and beyond, NaN, the infinities, the
// smallest denormal, a string, and a BigInt's TypeError.
func TestRegBitwiseToInt32(t *testing.T) {
	const src = `
		function or0(x) { return x | 0 }
		function ops(x, y) { return [x & y, x | y, x ^ y, x << y, x >> y, x >>> y, x & 255, x >>> 0, x << 3, x >> 1].join(",") }
		var xs = [3.7, -3.7, 0.5, -0, 2147483648, 4294967301, -2147483649, 1e18, -1e18, 9223372036854774784,
			9223372036854775808, -9223372036854775808, 1e300, NaN, Infinity, -Infinity, 5e-324, "12", 4503599627370497.5];
		var out = [xs.map(or0).join(",")];
		for (var i = 0; i < xs.length; i++) out.push(ops(xs[i], xs[(i + 3) % xs.length]));
		try { or0(1n) } catch (e) { out.push(e instanceof TypeError) }
		out.join(" ")`
	regRunBoth(t, src, regBitwiseWant, 3)
}

// regBitwiseWant is Node's answer.
const regBitwiseWant = "3,-3,0,0,-2147483648,5,2147483647,-1486618624,1486618624,-1024,0,0,0,0,0,0,0,12,2" +
	" 0,3,3,3,3,3,3,3,24,1" +
	" -2147483648,-3,2147483645,-3,-3,4294967293,253,4294967293,-24,-2" +
	" 0,5,5,0,0,0,0,0,0,0" +
	" 0,2147483647,2147483647,0,0,0,0,0,0,0" +
	" -2147483648,-1486618624,660865024,-2147483648,-2147483648,2147483648,0,2147483648,0,-1073741824" +
	" 0,1486618629,1486618629,5,5,5,5,5,40,2" +
	" 2147482624,-1,-2147482625,2147483647,2147483647,2147483647,255,2147483647,-8,1073741823" +
	" 0,-1486618624,-1486618624,-1486618624,-1486618624,2808348672,0,2808348672,991952896,-743309312" +
	" 0,1486618624,1486618624,1486618624,1486618624,1486618624,0,1486618624,-991952896,743309312" +
	" 0,-1024,-1024,-1024,-1024,4294966272,0,4294966272,-8192,-512" +
	" 0,0,0,0,0,0,0,0,0,0" +
	" 0,0,0,0,0,0,0,0,0,0" +
	" 0,0,0,0,0,0,0,0,0,0" +
	" 0,0,0,0,0,0,0,0,0,0" +
	" 0,12,12,0,0,0,0,0,0,0" +
	" 0,2,2,0,0,0,0,0,0,0" +
	" 0,3,3,0,0,0,0,0,0,0" +
	" 12,-3,-15,-2147483648,0,0,12,12,96,6" +
	" 0,2,2,2,2,2,2,2,16,1" +
	" true"

// A string operand of a numeric operator -- binary, bitwise, and with an
// immediate -- is converted where it is, a rope flattened once
// (numericOperand), in the native handlers' exits and the Go table alike:
// hex, exponents, spaces, -0, NaN for what is no number, ToInt32's
// wrap-around. The answers are node's.
func TestRegStringOperands(t *testing.T) {
	t.Parallel()
	const src = `(function () {
	function sub(a, b) { return a - b } function mul(a, b) { return a * b }
	function div(a, b) { return a / b } function mod(a, b) { return a % b }
	function pow(a, b) { return a ** b } function or(a, b) { return a | b }
	function and(a, b) { return a & b } function shl(a, b) { return a << b }
	function ushr(a, b) { return a >>> b } function orI(a) { return a | 0 }
	function shrI(a) { return a >> 1 } function mulI(a) { return a * 3 }
	const rope = " ".repeat(80) + "4294967297"
	const out = []
	for (let i = 0; i < 3; i++) out.push(
		sub("12", 5), sub(10, "2.75"), mul("3", "4"), div("7", "2"), mod("7", "-4"),
		pow("2", "10"), or("0x10", "1"), and("1e3", 255), shl("1", "31"), ushr("-1", "0"),
		orI(rope), orI("-2147483649"), shrI(" 42 "), mulI("-0"), 1 / mulI("-0"),
		sub("abc", 1), mul("", 7), orI("1n"), sub("Infinity", "1"), orI(".5e1"))
	return out.join()
})()`
	const want = "7,7.25,12,3.5,3,1024,17,232,-2147483648,4294967295,1,2147483647,21,0,-Infinity,NaN,0,0,Infinity,5,7,7.25,12,3.5,3,1024,17,232,-2147483648,4294967295,1,2147483647,21,0,-Infinity,NaN,0,0,Infinity,5,7,7.25,12,3.5,3,1024,17,232,-2147483648,4294967295,1,2147483647,21,0,-Infinity,NaN,0,0,Infinity,5"
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{}.withNative(native))
			defer r.Close()
			v, err := r.Run(compileForTest(t, src))
			if err != nil || r.strGo(v.String()) != want {
				t.Fatalf("got %v, %v, want %s", v, err, want)
			}
		})
	}
}
