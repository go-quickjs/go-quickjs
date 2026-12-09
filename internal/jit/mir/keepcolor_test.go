package mir

import (
	"testing"

	jscompile "github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// TestColorKeepsHolderListedLater colors keep cells where a held cell's
// holder is itself a held cell listed after it (c.heldCells): x2 is read
// from the object x1 is a cell of, and x1 from the object keep cell 0
// holds. A value whose pointer word is x2's keeps cell 0 live while it is,
// so cell 0 and cell 1, written while that value is live, are given cells
// of their own. A single pass over the held cells in their order had found
// x2's set before x1's was made -- empty -- and given both keeps one cell,
// the outer holder's object then free to be collected under the value.
func TestColorKeepsHolderListedLater(t *testing.T) {
	t.Parallel()
	for _, nk := range []int{2, 64, 65} {
		c := keepColorCore(t)
		f := c.f
		f.Keeps = nk
		ids := f.NumValues() - 1
		next := func() int { ids--; return ids }
		val := func(op ssa.Op, args ...*ssa.Value) *ssa.Value {
			return &ssa.Value{ID: next(), Op: op, Args: args}
		}
		a := val(ssa.OpKeep)
		a.Index = 0
		b := val(ssa.OpKeep)
		b.Index = 1
		h1 := val(ssa.OpLoadSlot)
		h1.Shadow = a
		x1 := val(ssa.OpPropCell, val(ssa.OpObjectOf, h1))
		h2 := val(ssa.OpLoadSlot)
		h2.Shadow = x1
		x2 := val(ssa.OpPropCell, val(ssa.OpObjectOf, h2))
		v := val(ssa.OpLoadSlot)
		v.Shadow = x2
		if ids < 0 {
			t.Fatalf("the function has %d values, too few", f.NumValues())
		}
		pos := make([]int, f.NumValues())
		pos[a.ID], pos[b.ID] = 0, 5
		iv := make([]interval, f.NumValues())
		iv[v.ID] = interval{v: v, start: 2, end: 20}
		c.heldCells = []*ssa.Value{x2, x1}
		if err := c.colorKeeps(iv, []*interval{&iv[v.ID]}, pos, []*ssa.Value{a, b}); err != nil {
			t.Fatal(err)
		}
		if f.Keeps != 2 || a.Index == b.Index {
			t.Errorf("keeps %d: %d cells, a in %d and b in %d; want 2 cells, a's and b's apart", nk, f.Keeps, a.Index, b.Index)
		}
	}
}

// keepColorCore is a core prepared for a small function, whose values
// number past what TestColorKeepsHolderListedLater's hand-made values need.
func keepColorCore(t *testing.T) *core {
	t.Helper()
	src := "function f(a, b) { var s = 0; for (var i = 0; i < a; i++) s = (s + i * b + (i ^ a) + (i & b)) | 0; return s }"
	ast, err := parser.Parse(src, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn, err := jscompile.Compile(ast, jscompile.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn = fn.Constants[0].Fn
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := ssa.Build(p)
	if err != nil {
		t.Fatal(err)
	}
	ssa.Optimize(f)
	enc := abi.Encoding{ValueSize: 16, StoreRef: 1, CallGo: 1}
	c, err := prepare(nil, f, enc, Settings(), amd64GPRs, amd64XMMs)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
