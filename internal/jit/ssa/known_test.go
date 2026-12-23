package ssa

import (
	"fmt"
	"testing"

	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
)

// TestBranchKnown builds functions whose conditions are known, each form of
// one alone and an ES5 class's helpers whole: the branches the build folds,
// and those left in the graph.
func TestBranchKnown(t *testing.T) {
	t.Parallel()
	for i, c := range []struct {
		src          string
		folded, left int
	}{
		// ToBoolean of a constant, by its kind.
		{`function f(x) { var u; if (u) return x; return 1 }`, 1, 0},
		{`function f(x) { var u = null; if (u) return x; return 1 }`, 1, 0},
		{`function f(x) { var u = 0; if (u) return x; return 1 }`, 1, 0},
		{`function f(x) { var u = 0 / 0; if (u) return x; return 1 }`, 1, 0},
		{`function f(x) { var u = 3; if (u) return x; return 1 }`, 1, 0},
		{`function f(x) { var u = false; if (u) return x; return 1 }`, 1, 0},
		{`function f(x) { var u = true; if (u) return x; return 1 }`, 1, 0},
		{`function f(x) { if (x) return x; return 1 }`, 0, 1},
		// Its negation, as a branch and as a value.
		{`function f(x) { var u; if (!u) return x; return 1 }`, 1, 0},
		{`function f(x) { var u, v = !u; if (v) return x; return 1 }`, 1, 0},
		// typeof of a constant, and a comparison with one.
		{`function f(x) { var u; if (typeof u === 'object') return x; return 1 }`, 1, 0},
		{`function f(x) { var u = null; if (typeof u === 'object') return x; return 1 }`, 1, 0},
		{`function f(x) { var u = 1; if (typeof u !== 'number') return x; return 1 }`, 1, 0},
		{`function f(x) { if (typeof x === 'function') return x; return 1 }`, 0, 1},
		{`function f(x) { var u; if (u === undefined) return x; return 1 }`, 1, 0},
		{`function f(x) { var u = null; if (u === undefined) return x; return 1 }`, 1, 0},
		{`function f(x) { var u = null; if (u == undefined) return x; return 1 }`, 1, 0},
		{`function f(x) { var u = 2; if (u === 2) return x; return 1 }`, 1, 0},
		{`function f(x) { var u; return u ?? x }`, 2, 0},
		{`function f(x) { var u; return u || x }`, 1, 0},
		{`function f(x) { var u; return u && x }`, 1, 0},
		// A phi whose inputs are all of one answer: made so, and once an
		// edge has gone; and one whose are not.
		{`function f(x) { var u; if (x) u = null; if (u) return x; return 1 }`, 1, 1},
		{`function f(x) { var v, u = 1; if (v) u = x; if (u === 1) return x; return 1 }`, 2, 0},
		{`function f(x) { var u = 1; if (x) u = 0; if (u) return x; return 1 }`, 0, 2},
		// What only the way not taken reaches goes with it, branches and
		// loops alike.
		{`function f(x) { var u; if (u) { if (x) x = 2; for (var i = 0; i < x; i++) x-- } return x }`, 1, 0},
		{`function f(x) { var u; if (u) { while (x) { if (x === 3) break; x-- } } return x }`, 1, 0},
		// A loop's test that keeps it from its first turn takes it out; one
		// that lets it in stays.
		{`function f(x) { for (var i = 0; i < 0; i++) x++; return x }`, 1, 0},
		{`function f(x) { for (var i = 0; i < 9; i++) x++; return x }`, 0, 2},
		// A variable from before the loop is a phi in it, whose way around is
		// not built yet.
		{`function f(x) { var u; for (var i = 0; i < x; i++) if (u) x++; return x }`, 0, 3},
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			fn := compiledFunctionForTest(t, c.src)
			p, err := jitcompile.LowerRegInline(fn.RegCode(), fn)
			if err != nil {
				t.Fatal(err)
			}
			f, err := Build(p)
			if err != nil {
				t.Fatal(err)
			}
			left := func() (n int) {
				for _, b := range f.Blocks {
					if b.Kind == BlockIf {
						n++
					}
				}
				return n
			}
			if err := Check(f); err != nil {
				t.Fatalf("%s: %v\n%s", c.src, err, f)
			}
			if n := left(); f.Folded != c.folded || n != c.left {
				t.Errorf("%s: %d branches folded and %d left, want %d and %d\n%s", c.src, f.Folded, n, c.folded, c.left, f)
			}
			Optimize(f)
			if err := Check(f); err != nil {
				t.Fatalf("%s: optimized: %v\n%s", c.src, err, f)
			}
		})
	}
}
