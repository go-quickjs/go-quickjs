package compile

import (
	"fmt"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// Every loop register code tests at its end is rotated: its test copied
// before the body, so that the body's first instruction is the loop's one
// way in and the builder's header (loopTest) -- a body past a branch's 16
// bits of offset, whose test ends in a far branch, the branch taken to a
// jmp of 32 bits back to the body past a jmp to the loop's end; a loop
// with no test, for (;;); and tests with an ||, whose copy had stopped at
// the first branch to the body and gone on into the test's rest. Left as
// they were, such loops had been entered at their test and at the body,
// and no loop pass saw them (TestJITCompileLinear's hints shape at 8,000
// statements, whose string additions no builder made). Each loop gives the
// language's answer, run by the IR's evaluator.
func TestLowerRegLoopsOneWayIn(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("s += i;\n", 34000)
	fns := regCompiled(t, fmt.Sprintf(`
function forLoop(n) { let s = 0; for (let i = 0; i < n; i++) {
%s} return s }
function whileLoop(n) { let s = 0, i = 0; while (i < n && i !== 7) {
%s i++ } return s }
function near(n) { let s = 0; for (let i = 0; i < n; i++) s += i; return s }
function forever(n) { let s = 0, i = 0; for (;;) { if (i >= n) break; s += i; i++ } return s }
function untilBreak(n) { let s = 0, i = 0; for (;; i++) { if (i >= n) return s; s += i } }
function either(a, n) { let s = 0, i = 0; while (i < n || a[i & 3] === 2) { s += i; i++ } return s }
function guarded(o, n) { let s = 0, i = 0; while (i < (o.x ?? n)) { s += i; i++ } return s }
`, body, body))
	for _, tc := range []struct {
		name string
		n    float64
		want float64
	}{
		{"forLoop", 3, 34000 * 3},
		{"forLoop", 0, 0},
		{"whileLoop", 3, 34000 * 3},
		{"whileLoop", 20, 34000 * 21},
		{"near", 10, 45},
		{"forever", 10, 45},
		{"untilBreak", 10, 45},
	} {
		fn := fns[tc.name]
		if n := len(fn.RegCode().Code); (tc.name == "forLoop" || tc.name == "whileLoop") && n < math.MaxInt16 {
			t.Fatalf("%s: %d register instructions, no far branch", tc.name, n)
		}
		p := regLowered(t, fn)
		if err := loopsOneWayIn(p); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		exit, err := regEvaluate(p, fn, tc.n)
		if err != nil || exit.Kind != ir.Returned || exit.Value.Kind != ir.Number || math.Float64frombits(exit.Value.Bits) != tc.want {
			t.Errorf("%s(%v): got %+v (%v), want %v", tc.name, tc.n, exit, err, tc.want)
		}
	}
	// Tests that read a property or an element, which leave to Go here.
	for _, name := range []string{"either", "guarded"} {
		if err := loopsOneWayIn(regLowered(t, fns[name])); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// loopsOneWayIn reports a loop of p entered past its header: an edge
// from outside a loop's body -- the instructions from its header, a
// backward jump's target, that reach that jump without passing the header
// -- to one of its instructions but the header.
func loopsOneWayIn(p *ir.Program) error {
	succs := func(pc int) []int {
		in := p.Code[pc]
		switch {
		case in.Op == ir.Jump:
			return []int{in.Target}
		case in.Op == ir.Branch || in.Op == ir.IterStep:
			return []int{pc + 1, in.Target}
		case in.Op == ir.Return:
			return nil
		}
		return []int{pc + 1}
	}
	preds := make([][]int, len(p.Code)+1)
	for pc := range p.Code {
		for _, s := range succs(pc) {
			if s >= 0 && s < len(preds) {
				preds[s] = append(preds[s], pc)
			}
		}
	}
	for back, in := range p.Code {
		if in.Op != ir.Jump && in.Op != ir.Branch || in.Target > back {
			continue
		}
		h := in.Target
		body := map[int]bool{h: true, back: true}
		work := []int{back}
		for len(work) > 0 {
			x := work[len(work)-1]
			work = work[:len(work)-1]
			for _, q := range preds[x] {
				if !body[q] && q >= h && q <= back {
					body[q] = true
					work = append(work, q)
				}
			}
		}
		for x := range body {
			if x == h {
				continue
			}
			for _, q := range preds[x] {
				if !body[q] {
					return fmt.Errorf("the loop of %d to %d is entered at %d from %d", h, back, x, q)
				}
			}
		}
	}
	return nil
}

// Typed code's loops are rotated as register code's are (loopTest): the
// micro-benchmarks' asm.js kernels, whose loops test at their end, each
// entered at its body alone. Left as they were, their loops had been
// entered at the test, and no loop pass saw them.
func TestLowerTypedLoopsOneWayIn(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("../../v8bench/microbench_extra.js")
	if err != nil {
		t.Fatal(err)
	}
	fns := typedCompiled(t, strings.ReplaceAll(string(b), "\r\n", "\n"))
	loops := 0
	for name, fn := range fns {
		p, err := LowerTyped(fn.RegTypedCode(), fn)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for back, in := range p.Code {
			if (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target <= back {
				loops++
			}
		}
		if err := loopsOneWayIn(p); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if loops < 12 {
		t.Errorf("%d loops in %d functions with typed code", loops, len(fns))
	}
}
