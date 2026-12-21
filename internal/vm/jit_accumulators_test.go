//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// accumulatorOps are the operations whose result may take an operand's
// register where the operand dies (mir's reusableOperands), each written
// with the loop's sum as its left operand and, for two, its right: the
// allocator gives a loop's sum and the header's phi it is computed from one
// register (mir's allocate, touches), so that each emitter writes its
// result over an operand it reads, which it must read before it writes.
// x is a number the turn makes, an int32 in the second list.
var accumulatorOps = [2][]string{
	{"s+x", "x+s", "s-x", "x-s", "s*x", "x*s", "s/x", "x/s", "Math.min(s,x)", "Math.min(x,s)",
		"Math.max(s,x)", "Math.max(x,s)", "-s", "Math.abs(s)", "Math.sqrt(s)", "Math.floor(s)",
		"Math.ceil(s)", "Math.trunc(s)", "Math.round(s)", "Math.sign(s)", "Math.fround(s)"},
	{"(s+x)|0", "(x+s)|0", "(s-x)|0", "(x-s)|0", "s&x", "x&s", "s|x", "x|s", "s^x", "x^s",
		"s<<x", "x<<s", "s>>x", "x>>s", "(s>>>x)|0", "(x>>>s)|0", "Math.imul(s,x)",
		"Math.imul(x,s)", "~s", "s+x", "s-x", "x-s"},
}

// Each operation an emitter writes over an operand it reads, the loop's
// sum carried in the header's phi's register, in a loop and in a loop's
// inner loop, gives the interpreter's answers: an int32 sum that
// overflows, the second list's last three, among them.
func TestJITAccumulatorOps(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var setup strings.Builder
	var rounds, names []string
	for kind, ops := range accumulatorOps {
		for i, op := range ops {
			init, x := "-1.75", "i*0.25+0.5"
			if kind == 1 {
				init, x = "5", "(i*7+3)|0"
				if i >= len(ops)-3 {
					// No |0: an int32 sum that overflows, checked.
					init, x = "2147483000", "(i*7+3)|0"
				}
			}
			name := fmt.Sprintf("a%d_%d", kind, i)
			fmt.Fprintf(&setup, "function %s(n){var s=%s;for(var i=0;i<n;i++){var x=%s;s=%s}return s}\n", name, init, x, op)
			fmt.Fprintf(&setup, "function %sn(n){var s=%s;for(var i=0;i<n;i++){for(var j=0;j<4;j++){var x=%s+j;s=%s}}return s}\n", name, init, x, op)
			names = append(names, name, name+"n")
			for _, n := range []string{"3", "40", "200"} {
				rounds = append(rounds, name+"("+n+")", name+"n("+n+")")
			}
		}
	}
	r := jitAgreesForTest(t, setup.String(), rounds...)
	for _, name := range names {
		jitNativeForTest(t, r, name)
	}
}
