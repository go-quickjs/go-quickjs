package ssa

import (
	"math"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// aliasCase adds to loadsCase the arrays an element store tells apart.
type aliasCase struct {
	loadsCase
}

func newAliasCase(t *testing.T, n int, edges ...[2]int) aliasCase {
	return aliasCase{newLoadsCase(t, n, edges...)}
}

// fresh is an array an allocation makes in block i: its value, and its
// guard op's pointer.
func (c aliasCase) fresh(i int, op Op) (*Value, *Value) {
	b := c.blocks[i]
	call := c.f.newValue(b, OpCall, Tagged)
	call.IC = &InlineCache{Calls: []*CallSite{{Alloc: true, Literal: true}}}
	x := c.f.newValue(b, OpKept, Tagged, c.f.newValue(b, OpCallCell, Source, call), call)
	return x, c.f.newValue(b, op, Ptr, x)
}

// param is an array the function is entered with, and its guard op's
// pointer, in block 0.
func (c aliasCase) param(op Op) (*Value, *Value) {
	x := c.f.newValue(c.blocks[0], OpLoadSlot, Tagged)
	x.Aux = 1
	return x, c.f.newValue(c.blocks[0], op, Ptr, x)
}

// other is an array of any other value -- one loaded from a property's
// cell -- in block i.
func (c aliasCase) other(i int, op Op) (*Value, *Value) {
	b := c.blocks[i]
	o := c.obj(i)
	x := c.f.newValue(b, OpLoadCell, Tagged, c.prop(i, OpPropCell, Source, o, shape3, 2))
	return x, c.f.newValue(b, op, Ptr, x)
}

// any is an index of no constant value, in block i.
func (c aliasCase) any(i int) *Value {
	x := c.f.newValue(c.blocks[0], OpLoadSlot, Tagged)
	x.Aux = 2
	return c.f.newValue(c.blocks[i], OpUnboxF64, Float64, x)
}

// at is the constant index k in block i.
func (c aliasCase) at(i int, k float64) *Value {
	v := c.f.newValue(c.blocks[i], OpConstF64, Float64)
	v.Const.Bits = math.Float64bits(k)
	return v
}

func (c aliasCase) read(i int, a, k *Value) *Value {
	return c.f.newValue(c.blocks[i], OpElemRead, Float64, a, k)
}

func (c aliasCase) write(i int, op Op, a, k *Value) *Value {
	x := c.num(i)
	if op == OpElemStore {
		x = c.box(i, x)
	}
	return c.f.newValue(c.blocks[i], op, None, a, k, x)
}

// An element store kills the elements of the arrays that may be its own
// alone (load-elimination.cc 41-66, MayAlias): an allocation's array is
// no other allocation's, no constant and none the function was entered
// with; those may be each other, and any other value may be any array.
func TestFactsElementAliases(t *testing.T) {
	for _, tc := range []struct {
		name        string
		read, write string
		replaced    bool
	}{
		{"two allocations", "fresh", "fresh2", true},
		{"an allocation and a parameter", "fresh", "param", true},
		{"a parameter and an allocation", "param", "fresh", true},
		{"two parameters may be one", "param", "param2", false},
		{"a parameter and a constant may be one", "param", "const", false},
		{"an allocation and another value may be one", "fresh", "other", false},
		{"another value and an allocation may be one", "other", "fresh", false},
		{"an allocation and a constant", "fresh", "const", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newAliasCase(t, 1)
			arrays := map[string]*Value{}
			_, arrays["fresh"] = c.fresh(0, OpArrayOf)
			_, arrays["fresh2"] = c.fresh(0, OpArrayOf)
			_, arrays["param"] = c.param(OpArrayOf)
			_, arrays["param2"] = c.param(OpArrayOf)
			_, arrays["other"] = c.other(0, OpArrayOf)
			arrays["const"] = c.f.newValue(c.blocks[0], OpArrayOf, Ptr, c.f.newValue(c.blocks[0], OpConst, Tagged))
			a, k := arrays[tc.read], c.num(0)
			r1 := c.read(0, a, k)
			c.write(0, OpElemWrite, arrays[tc.write], k)
			r2 := c.read(0, a, k)
			want := r2
			if tc.replaced {
				want = r1
			}
			c.run(map[*Value]*Value{c.use(0, r2): want})
		})
	}
	t.Run("an allocation stored and read back", func(t *testing.T) {
		// The array escapes into a property and comes back as another
		// value, which may be it.
		c := newAliasCase(t, 1)
		x, a := c.fresh(0, OpArrayOf)
		o := c.obj(0)
		c.prop(0, OpPropWrite, None, o, shape1, 0, x)
		y := c.f.newValue(c.blocks[0], OpCall, Tagged, o)
		y.IC = &InlineCache{Calls: []*CallSite{{Go: GoIndex}}}
		b := c.f.newValue(c.blocks[0], OpArrayOf, Ptr, c.f.newValue(c.blocks[0], OpKept, Tagged, c.f.newValue(c.blocks[0], OpCallCell, Source, y), y))
		k := c.num(0)
		c.read(0, a, k)
		c.write(0, OpElemWrite, b, k)
		r := c.read(0, a, k)
		c.run(map[*Value]*Value{c.use(0, r): r})
	})
	t.Run("an allocation kills nothing", func(t *testing.T) {
		c := newAliasCase(t, 1)
		_, p := c.param(OpArrayOf)
		o := c.obj(0)
		k := c.num(0)
		r1, f1 := c.read(0, p, k), c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.fresh(0, OpArrayOf)
		r2, f2 := c.read(0, p, k), c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.run(map[*Value]*Value{c.use(0, r2): r1, c.use(0, f2): f1})
	})
	t.Run("an allocation in a loop", func(t *testing.T) {
		// 0 -> 1 -> 2 -> 1, 1 -> 3: the loop allocates and writes its own
		// array; the parameter's element read before it holds.
		c := newAliasCase(t, 4, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 1}, [2]int{1, 3})
		_, p := c.param(OpArrayOf)
		k := c.num(0)
		r1 := c.read(0, p, k)
		_, a := c.fresh(2, OpArrayOf)
		c.write(2, OpElemWrite, a, k)
		in, after := c.read(2, p, k), c.read(3, p, k)
		c.run(map[*Value]*Value{c.use(2, in): r1, c.use(3, after): r1})
	})
}

// An element at an index no store's index can be survives it, in an
// Array (load-elimination.cc 170-191, AbstractElements::Kill): constant
// indexes apart. A typed array's store kills every index, of any array
// that may share its buffer.
func TestFactsElementIndexes(t *testing.T) {
	t.Run("constants apart", func(t *testing.T) {
		c := newAliasCase(t, 1)
		_, p := c.param(OpArrayOf)
		_, q := c.param(OpArrayOf)
		r0, r1 := c.read(0, p, c.at(0, 0)), c.read(0, q, c.at(0, 2))
		c.write(0, OpElemWrite, p, c.at(0, 1))
		c.write(0, OpElemStore, q, c.at(0, 3))
		s0, s1 := c.read(0, p, c.at(0, 0)), c.read(0, q, c.at(0, 2))
		c.run(map[*Value]*Value{c.use(0, s0): r0, c.use(0, s1): r1})
	})
	t.Run("the same constant", func(t *testing.T) {
		c := newAliasCase(t, 1)
		_, p := c.param(OpArrayOf)
		_, q := c.param(OpArrayOf)
		c.read(0, p, c.at(0, 1))
		c.write(0, OpElemWrite, q, c.at(0, 1))
		s := c.read(0, p, c.at(0, 1))
		c.run(map[*Value]*Value{c.use(0, s): s})
	})
	t.Run("any index", func(t *testing.T) {
		c := newAliasCase(t, 1)
		_, p := c.param(OpArrayOf)
		c.read(0, p, c.at(0, 0))
		c.write(0, OpElemWrite, p, c.any(0))
		s := c.read(0, p, c.at(0, 0))
		c.run(map[*Value]*Value{c.use(0, s): s})
	})
	t.Run("an index read at any", func(t *testing.T) {
		c := newAliasCase(t, 1)
		_, p := c.param(OpArrayOf)
		k := c.any(0)
		c.read(0, p, k)
		c.write(0, OpElemWrite, p, c.at(0, 3))
		s := c.read(0, p, k)
		c.run(map[*Value]*Value{c.use(0, s): s})
	})
	t.Run("a typed array's store", func(t *testing.T) {
		// Two views of one buffer: Float64Array a's [0] and Uint8Array b's
		// [1] overlap.
		c := newAliasCase(t, 1)
		_, a := c.param(OpIndexedOf)
		_, b := c.param(OpIndexedOf)
		c.read(0, a, c.at(0, 0))
		c.write(0, OpElemWrite, b, c.at(0, 1))
		s := c.read(0, a, c.at(0, 0))
		c.run(map[*Value]*Value{c.use(0, s): s})
	})
	t.Run("another value's store at a constant and an allocation", func(t *testing.T) {
		for _, at := range []float64{0, 1} {
			c := newAliasCase(t, 1)
			_, a := c.fresh(0, OpIndexedOf)
			_, u := c.other(0, OpArrayOf)
			r := c.read(0, a, c.at(0, 0))
			c.write(0, OpElemStore, u, c.at(0, at))
			s := c.read(0, a, c.at(0, 0))
			want := s
			if at == 1 {
				want = r
			}
			c.run(map[*Value]*Value{c.use(0, s): want})
		}
	})
	t.Run("an Array's store and another value's elements", func(t *testing.T) {
		c := newAliasCase(t, 1)
		_, u := c.other(0, OpIndexedOf)
		_, p := c.param(OpArrayOf)
		r := c.read(0, u, c.at(0, 0))
		c.write(0, OpElemWrite, p, c.at(0, 1))
		s := c.read(0, u, c.at(0, 0))
		c.run(map[*Value]*Value{c.use(0, s): r})
	})
}

// An array's length survives element stores that cannot grow it -- a
// typed array's -- and those into an array that cannot be it; a store
// that may grow an Array (load-elimination.cc 1394-1400,
// MaybeGrowFastElements) and a write by a key, which may be a length's,
// kill it, and a call. A string's length nothing kills. An element's cell
// moves with its array's growth.
func TestFactsLengths(t *testing.T) {
	length := func(c aliasCase, x *Value) *Value {
		return c.f.newValue(c.blocks[0], OpLength, Float64, x)
	}
	t.Run("a typed array's store", func(t *testing.T) {
		c := newAliasCase(t, 1)
		x, _ := c.param(OpArrayOf)
		_, b := c.param(OpIndexedOf)
		l1 := length(c, x)
		c.f.newValue(c.blocks[0], OpBigElemWrite, None, b, c.num(0), c.num(0))
		l2 := length(c, x)
		c.run(map[*Value]*Value{c.use(0, l2): l1})
	})
	for _, op := range []Op{OpElemWrite, OpElemStore} {
		t.Run("a store that may grow, "+op.String(), func(t *testing.T) {
			c := newAliasCase(t, 1)
			x, a := c.param(OpArrayOf)
			l1 := length(c, x)
			c.write(0, op, a, c.at(0, 3))
			l2 := length(c, x)
			c.run(map[*Value]*Value{c.use(0, l2): l2})
			_ = l1
		})
	}
	t.Run("a store into an allocation", func(t *testing.T) {
		c := newAliasCase(t, 1)
		x, _ := c.param(OpArrayOf)
		_, a := c.fresh(0, OpArrayOf)
		l1 := length(c, x)
		c.write(0, OpElemWrite, a, c.num(0))
		l2 := length(c, x)
		c.run(map[*Value]*Value{c.use(0, l2): l1})
	})
	t.Run("a write by a key", func(t *testing.T) {
		c := newAliasCase(t, 1)
		x, _ := c.param(OpArrayOf)
		l1 := length(c, x)
		c.prop(0, OpPropWrite, None, c.obj(0), 0, 0, c.f.newValue(c.blocks[0], OpConst, Tagged))
		l2 := length(c, x)
		c.run(map[*Value]*Value{c.use(0, l2): l2})
		_ = l1
	})
	t.Run("a write of a known shape", func(t *testing.T) {
		c := newAliasCase(t, 1)
		x, _ := c.param(OpArrayOf)
		l1 := length(c, x)
		c.prop(0, OpPropWrite, None, c.obj(0), shape1, 0, c.f.newValue(c.blocks[0], OpConst, Tagged))
		l2 := length(c, x)
		c.run(map[*Value]*Value{c.use(0, l2): l1})
	})
	t.Run("a string's", func(t *testing.T) {
		// 0 -> 1, 0 -> 2: s is a string on 0's true edge.
		c := newAliasCase(t, 3, [2]int{0, 1}, [2]int{0, 2})
		s := c.f.newValue(c.blocks[0], OpLoadSlot, Tagged)
		is := c.f.newValue(c.blocks[0], OpTypeIs, Bool, s)
		is.Index = ir.TypeString
		c.blocks[0].Kind, c.blocks[0].Control = BlockIf, is
		l1 := c.f.newValue(c.blocks[1], OpLength, Float64, s)
		c.call(1, GoCall)
		l2 := c.f.newValue(c.blocks[1], OpLength, Float64, s)
		m1 := c.f.newValue(c.blocks[2], OpLength, Float64, s)
		c.call(2, GoCall)
		m2 := c.f.newValue(c.blocks[2], OpLength, Float64, s)
		c.run(map[*Value]*Value{c.use(1, l2): l1, c.use(2, m2): m2})
		_ = m1
	})
	t.Run("an element's cell", func(t *testing.T) {
		c := newAliasCase(t, 1)
		_, p := c.param(OpArrayOf)
		_, a := c.fresh(0, OpArrayOf)
		k := c.at(0, 0)
		cell := func() *Value { return c.f.newValue(c.blocks[0], OpElemCell, Source, p, k) }
		c1 := cell()
		c.write(0, OpElemWrite, a, c.at(0, 5))
		c2 := cell()
		c.write(0, OpElemWrite, p, c.at(0, 5))
		c3 := cell()
		c.run(map[*Value]*Value{c.use(0, c2): c1, c.use(0, c3): c3})
	})
}
