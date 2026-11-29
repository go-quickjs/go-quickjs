package ssa

import "testing"

// gvnCase adds to loadsCase the values the walk numbers.
type gvnCase struct {
	loadsCase
}

func newGVNCase(t *testing.T, n int, edges ...[2]int) gvnCase {
	return gvnCase{newLoadsCase(t, n, edges...)}
}

// op is a value of op over args in block i, with aux and index.
func (c gvnCase) op(i int, op Op, t Type, aux, index int, args ...*Value) *Value {
	v := c.f.newValue(c.blocks[i], op, t, args...)
	v.Aux, v.Index = aux, index
	return v
}

// val is a number of block i no other value is: a slot's, loaded.
func (c gvnCase) val(i int) *Value {
	v := c.f.newValue(c.blocks[i], OpLoadSlot, Float64)
	v.Aux = v.ID
	return v
}

// consti is the int32 constant bits in block i.
func (c gvnCase) consti(i int, bits uint64) *Value {
	v := c.f.newValue(c.blocks[i], OpConstI32, Int32)
	v.Const.Bits = bits
	return v
}

// keep is a value of block i that uses x and that the walk does not
// number, to see what replaced x.
func (c gvnCase) keep(i int, x *Value) *Value {
	return c.f.newValue(c.blocks[i], OpFreeze, None, x)
}

// A value of the same operation and operands as one that dominates it is
// that one: in its block, below it, in a loop it is outside of, whatever
// the code between writes or calls; one of another block that does not
// dominate it is not, nor one that differs in an operand or a constant.
func TestFactsNumbered(t *testing.T) {
	t.Run("in a block", func(t *testing.T) {
		c := newGVNCase(t, 1)
		x := c.val(0)
		a := c.op(0, OpToInt32, Int32, 0, 0, x)
		b := c.op(0, OpToInt32, Int32, 0, 0, x)
		ka, kb := c.keep(0, a), c.keep(0, b)
		c.run(map[*Value]*Value{ka: a, kb: a})
		if c.f.FactCounts.Numbered != 1 {
			t.Errorf("numbered %d, want 1", c.f.FactCounts.Numbered)
		}
	})
	t.Run("constants by their bits", func(t *testing.T) {
		c := newGVNCase(t, 1)
		x := c.op(0, OpToInt32, Int32, 0, 0, c.val(0))
		a := c.op(0, OpAndI32, Int32, 0, 0, x, c.consti(0, 0x3fff))
		b := c.op(0, OpAndI32, Int32, 0, 0, x, c.consti(0, 0x3fff))
		d := c.op(0, OpAndI32, Int32, 0, 0, x, c.consti(0, 0x7fff))
		s := c.op(0, OpSarI32, Int32, 0, 0, x, c.consti(0, 0x3fff))
		c.run(map[*Value]*Value{c.keep(0, a): a, c.keep(0, b): a, c.keep(0, d): d, c.keep(0, s): s})
	})
	t.Run("commuted", func(t *testing.T) {
		c := newGVNCase(t, 1)
		x, y := c.val(0), c.val(0)
		a := c.op(0, OpAddF64, Float64, 0, 0, x, y)
		b := c.op(0, OpAddF64, Float64, 0, 0, y, x)
		d := c.op(0, OpSubF64, Float64, 0, 0, x, y)
		e := c.op(0, OpSubF64, Float64, 0, 0, y, x)
		c.run(map[*Value]*Value{c.keep(0, a): a, c.keep(0, b): a, c.keep(0, d): d, c.keep(0, e): e})
	})
	t.Run("constants of the operation", func(t *testing.T) {
		c := newGVNCase(t, 1)
		x, y := c.val(0), c.val(0)
		lt := c.op(0, OpCmpF64, Bool, 1, 0, x, y)
		gt := c.op(0, OpCmpF64, Bool, 3, 0, x, y)
		lt2 := c.op(0, OpCmpF64, Bool, 1, 0, x, y)
		strict := c.op(0, OpEqTagged, Bool, 0, 1, x, y)
		loose := c.op(0, OpEqTagged, Bool, 0, 0, x, y)
		strict2 := c.op(0, OpEqTagged, Bool, 0, 1, y, x)
		c.run(map[*Value]*Value{c.keep(0, lt): lt, c.keep(0, gt): gt, c.keep(0, lt2): lt, c.keep(0, strict): strict, c.keep(0, loose): loose, c.keep(0, strict2): strict})
	})
	t.Run("dominated only", func(t *testing.T) {
		// 0 -> 1, 0 -> 2, 1 -> 3, 2 -> 3: the arms' own values are not the
		// merge's; the dominator's are, through a call.
		c := newGVNCase(t, 4, [2]int{0, 1}, [2]int{0, 2}, [2]int{1, 3}, [2]int{2, 3})
		x, y := c.val(0), c.val(0)
		top := c.op(0, OpMulF64, Float64, 0, 0, x, y)
		arm := c.op(1, OpMulF64, Float64, 0, 0, x, y)
		c.call(1, GoCall)
		armSum := c.op(1, OpAddF64, Float64, 0, 0, x, y)
		other := c.op(2, OpAddF64, Float64, 0, 0, x, y)
		merge := c.op(3, OpAddF64, Float64, 0, 0, x, y)
		mergeMul := c.op(3, OpMulF64, Float64, 0, 0, y, x)
		c.run(map[*Value]*Value{c.keep(1, arm): top, c.keep(1, armSum): armSum, c.keep(2, other): other, c.keep(3, merge): merge, c.keep(3, mergeMul): top})
	})
	t.Run("loop", func(t *testing.T) {
		// 0 -> 1 -> 2 -> 1, 1 -> 3: the loop's value of operands from
		// outside is the one made before it, through a store and a call in
		// the loop; one the loop makes is not the exit's.
		c := newGVNCase(t, 4, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 1}, [2]int{1, 3})
		x := c.val(0)
		before := c.op(0, OpToInt32, Int32, 0, 0, x)
		o := c.obj(0)
		c.prop(2, OpPropWrite, None, o, shape1, 0, c.box(2, x))
		c.call(2, GoCall)
		body := c.op(2, OpToInt32, Int32, 0, 0, x)
		inner := c.op(2, OpNegF64, Float64, 0, 0, c.op(2, OpI32ToF64, Float64, 0, 0, body))
		after := c.op(3, OpNegF64, Float64, 0, 0, c.op(3, OpI32ToF64, Float64, 0, 0, before))
		c.run(map[*Value]*Value{c.keep(2, body): before, c.keep(2, inner): inner, c.keep(3, after): after})
	})
	t.Run("branch tests", func(t *testing.T) {
		// A comparison a branch tests is left to it; one nothing branches
		// on is found.
		c := newGVNCase(t, 3, [2]int{0, 1}, [2]int{0, 2})
		x, y := c.val(0), c.val(0)
		top := c.op(0, OpCmpF64, Bool, 1, 0, x, y)
		c.blocks[0].Kind, c.blocks[0].Control = BlockIf, top
		tested := c.op(1, OpCmpF64, Bool, 1, 0, x, y)
		c.blocks[1].Control = tested
		lt := c.op(2, OpCmpF64, Bool, 2, 0, x, y)
		lt2 := c.op(2, OpCmpF64, Bool, 2, 0, x, y)
		// An equality is found where a branch tests it too.
		eq := c.op(0, OpEqTagged, Bool, 0, 1, x, y)
		eq2 := c.op(2, OpEqTagged, Bool, 0, 1, x, y)
		c.blocks[2].Control = eq2
		c.run(map[*Value]*Value{c.keep(1, tested): tested, c.keep(2, lt2): lt})
		if c.blocks[1].Control != tested || c.blocks[2].Control != eq {
			t.Errorf("controls %v %v, want %v %v", c.blocks[1].Control, c.blocks[2].Control, tested, eq)
		}
	})
}
