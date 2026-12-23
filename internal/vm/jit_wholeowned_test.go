//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// An operator Go runs whole for a native callee whose frame has its
// parameters alone writes nothing past them, where native code keeps what
// is its own. The product gives back the BigInt its destination held, and
// the slot cleared for that was the frame's own: the callee's balance read
// undefined and the sum threw, and a frame's record there was a fault that
// ended the process. A power gives none back, but its operator's number was
// read as the mark that says so: x0 was lost, the second turn's result NaN.
func TestJITWholeKeepsNativeSlots(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var three = { valueOf() { return 3 } }, eleven = { valueOf() { return 11 } };
		function pow(x0, y) { var s; for (var i = 0; i < 2; i++) { var x = x0; s = x ** y } return s }
		function powers(n) { let bad = 0; for (let i = 0; i < n; i++) if (pow(three, eleven) !== 177147) bad++; return bad }
		var amount = { valueOf() { return 3n << 100n } }, five = { valueOf() { return 5n } };
		function interest(balance, rate) { let sum = 0n; for (let i = 0; i < 3; i++) { const b = balance; sum = b * rate } return sum + balance }
		function products(n) { let bad = 0; for (let i = 0; i < n; i++) if (interest(amount, five) !== 18n << 100n) bad++; return bad }
		function less(x0, y) { let v0 = x0 - y, v1 = x0 - v0, v2 = v0 - v1; v1 = y - v2; v0 = x0 - y; v1 = y - v1; return x0 + y + v0 + v1 + v2 }
		function differences(n) { let bad = 0; for (let i = 0; i < n; i++) if (less(amount, five) !== (3n << 100n) * 4n - 20n) bad++; return bad }`
	for _, c := range []struct{ call, op string }{
		{"powers(400)", "whole bin"}, {"products(400)", "whole mul"}, {"differences(400)", "whole sub"},
	} {
		t.Run(c.call, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.jitState().reporting = true
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			for i := range 12 {
				v, err := r.Run(compileForTest(t, c.call))
				if err != nil || !v.IsNumber() || v.Number() != 0 {
					t.Fatalf("round %d: %v wrong results of 400, error %v", i, v, err)
				}
			}
			if n := r.RegNativeStats().GoCallOps[c.op]; n == 0 {
				t.Error("no operator run whole by Go for native code: this tests nothing")
			}
		})
	}
}

// regOwnedDest reads the mark of a destination that gives back the BigInt
// it held in the operations that take one, and in no other, whatever its X
// holds: RBin's and RUnary's is the operator's number, and a power's has the
// mark's bit.
func TestRegOwnedDest(t *testing.T) {
	t.Parallel()
	for op := range bytecode.ROpCount {
		marked := op == bytecode.RAdd || op == bytecode.RSub || op == bytecode.RMul
		for x := range 256 {
			reg, ok := regOwnedDest(bytecode.MakeR(op, uint8(x), 7, 1, 2))
			if want := marked && x&int(bytecode.RArithOwnA) != 0; ok != want || reg != 7 {
				t.Fatalf("%v with X %d: register %d, %v; want 7, %v", op, x, reg, ok, want)
			}
		}
	}
	if w := bytecode.MakeR(bytecode.RBin, uint8(bytecode.OpPow), 7, 1, 2); w.X()&uint8(bytecode.RArithOwnA) == 0 {
		t.Error("a power's operator number has not the mark's bit: this tests nothing")
	}
}
