//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package verify

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A loop's sum computed by an operation whose result may take its left
// operand's register (mir's reusableOperands) keeps the header's phi's
// register, in a loop and in an inner loop: no move on the edges inside
// the loops, so that the emitter writes its result over the operand it
// reads -- what internal/vm's TestJITAccumulatorOps runs for every such
// operation, its answers checked. amd64's float operations take the left
// operand's register alone, SSE's two-operand form.
func TestMirAccumulatorsShareRegisters(t *testing.T) {
	t.Parallel()
	enc := abi.Encoding{ValueSize: 16, NumOffset: 0, RefOffset: 8,
		Undefined: 0xFFF8000000000001, Null: 0xFFF8000000000002, True: 0xFFF8000000000103,
		False: 0xFFF8000000000003, Uninitialized: 0xFFF8000000000008, CanonicalNaN: 0x7FF8000000000000,
		Object: 0xFFF8000000000007, Mega: true, UndefinedCell: 0x60000, StoreRef: 0x70000, WriteBarrier: 0x71000}
	var srcs []string
	for _, op := range []string{"s+x", "s-x", "s*x", "s/x", "-s"} {
		srcs = append(srcs,
			fmt.Sprintf("function f(n){var s=1.5;for(var i=0;i<n;i++){var x=i*0.25+0.5;s=%s}return s}", op),
			fmt.Sprintf("function f(n){var s=1.5;for(var i=0;i<n;i++){for(var j=0;j<8;j++){var x=i*0.25+j*0.5+0.5;s=%s}}return s}", op))
	}
	for _, op := range []string{"(s+x)|0", "(x+s)|0", "(s-x)|0", "(x-s)|0", "s&x", "x&s", "s|x", "x|s", "s^x", "x^s",
		"s<<x", "x<<s", "s>>x", "x>>s", "(s>>>x)|0", "(x>>>s)|0", "~s"} {
		srcs = append(srcs,
			fmt.Sprintf("function f(n){var s=5;for(var i=0;i<n;i++){var x=(i*7+3)|0;s=%s}return s}", op),
			fmt.Sprintf("function f(n){var s=5;for(var i=0;i<n;i++){for(var j=0;j<8;j++){var x=(i*7+j*3+1)|0;s=%s}}return s}", op))
	}
	for _, src := range srcs {
		p := lowered(t, src)[0]
		q := *p
		q.Bytes = nil
		f, err := ssa.BuildWith(&q, stepping{props{p: p}})
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		regShape(f, &q)
		ssa.Optimize(f)
		mc, err := mir.CompileAMD64With(f, enc, annotated())
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if m, e := loopEdgeMoves(f, mc); e == 0 || m != 0 {
			t.Errorf("%s: %d moves on %d edges inside its loops, want none", src, m, e)
		}
	}
}
