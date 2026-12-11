package ssa

import (
	"math"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// A candidate dropped for want of a reason may be what a step another
// candidate accepted takes as its operand: that step is then no longer
// accepted, and the other is dropped too (intPhis' filter, to its fixed
// point). Here Q, a phi of 0 and an entry's number, has no reason of its
// own -- no conversion or step among its arguments, no candidate taking
// it -- while P, a loop's counter, takes a step of Q's, a + 1, from
// before its loop, and its own step in it. Kept, P's int32 phi had taken
// Q as an entry's number, checked an int32 (OpCheckI32) with no state to
// exit to, which the backend dereferenced: Web Tooling's buble, wrap's
// and addDeclaration's compiles, refused as a crash 35 times a run.
func TestIntPhisDropsAStepOfADroppedPhi(t *testing.T) {
	t.Parallel()
	f := &Func{ThisSlot: -1, Kinds: []uint8{}}
	b0, b1, b2 := f.newBlock(0), f.newBlock(-1), f.newBlock(5)
	b3, b4, b5 := f.newBlock(8), f.newBlock(9), f.newBlock(12)
	f.Entries = []Entry{{Block: b0}, {PC: 5, Block: b1}}
	link(b0, b2)
	link(b1, b2)
	link(b2, b3)
	link(b3, b4)
	link(b4, b3)
	link(b3, b5)
	guard := int(ir.GuardExit)
	num := func(b *Block, n float64) *Value {
		v := f.newValue(b, OpConstF64, Float64)
		v.Const = ir.Value{Kind: ir.Number, Bits: math.Float64bits(n)}
		return v
	}
	// unboxOf is the number its block reads from a slot holding x's box,
	// by a guard that exits to a state of its own.
	unboxOf := func(b *Block, x *Value) *Value {
		v := f.newValue(b, OpUnboxF64, Float64, f.newValue(b, OpBoxF64, Tagged, x))
		v.Aux, v.State = guard, &FrameState{}
		return v
	}
	step := func(b *Block, x *Value) *Value {
		v := f.newValue(b, OpAddF64, Float64, unboxOf(b, x), num(b, 1))
		v.Aux = guard
		return v
	}
	q := f.newValue(b2, OpPhi, Float64)
	p := f.newValue(b3, OpPhi, Float64)
	zero := num(b0, 0)
	entry := f.newValue(b1, OpUnboxF64, Float64, f.newValue(b1, OpLoadSlot, Tagged))
	entry.Aux, entry.State = guard, &FrameState{}
	q.Args = []*Value{zero, entry}
	a := step(b2, q)
	b := step(b4, p)
	p.Args = []*Value{a, b}
	for _, x := range []*Value{zero, entry, a, b} {
		x.Uses++
	}
	b5.Control = f.newValue(b5, OpBoxF64, Tagged, p)
	intPhis(f)
	for _, blk := range f.Blocks {
		for _, v := range blk.Values {
			if (v.Op == OpCheckI32 || v.Op == OpAddI32Ov || v.Op == OpSubI32Ov) && v.State == nil {
				t.Errorf("%v (%v) guards with no state to exit to:\n%s", v, v.Op, f)
			}
		}
	}
}
