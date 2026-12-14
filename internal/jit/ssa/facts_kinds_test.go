package ssa

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// kindsCase adds to loadsCase the guards of what a value is.
type kindsCase struct {
	loadsCase
}

func newKindsCase(t *testing.T, n int, edges ...[2]int) kindsCase {
	return kindsCase{newLoadsCase(t, n, edges...)}
}

// param is a value the function is entered with, in block 0.
func (c kindsCase) param() *Value {
	v := c.f.newValue(c.blocks[0], OpLoadSlot, Tagged)
	v.Aux = 1
	return v
}

// guard is a guard op of x in block i, of index index.
func (c kindsCase) guard(i int, op Op, x *Value, index int) *Value {
	t := Ptr
	switch op {
	case OpUnboxF64:
		t = Float64
	case OpCheckInit:
		t = None
	}
	v := c.f.newValue(c.blocks[i], op, t, x)
	v.Index = index
	return v
}

// branch ends block i with a branch on typeof x === the type t (negated
// where not), its successors the block's first and second.
func (c kindsCase) branch(i int, x *Value, t int, not bool) *Value {
	b := c.blocks[i]
	v := c.f.newValue(b, OpTypeIs, Bool, x)
	v.Index = t
	if not {
		v.Const.Bits = 1
	}
	b.Kind, b.Control = BlockIf, v
	return v
}

// known runs the walk; each of want's guards should check nothing (be
// Known, a number's word, or no check), or check still.
func (c kindsCase) known(want map[*Value]bool) {
	c.t.Helper()
	knownFacts(c.f, dominators(c.f))
	for v, w := range want {
		got := v.Known || v.Op == OpNumberF64 || v.Op == OpInvalid
		if got != w {
			c.t.Errorf("%v (in b%d) checks nothing: %v, want %v", v, v.Block.ID, got, w)
		}
	}
}

// A guard of what a value is that a dominating guard of the same value
// implies is that guard: an Array is an object, and an Array or a typed
// array; an object is none of them in particular.
func TestFactsKindsImplied(t *testing.T) {
	t.Run("a number keeps its unboxed double", func(t *testing.T) {
		t.Parallel()
		c := newKindsCase(t, 2, [2]int{0, 1})
		x := c.param()
		first := c.guard(0, OpUnboxF64, x, 0)
		again := c.guard(1, OpUnboxF64, x, 0)
		c.run(map[*Value]*Value{c.use(1, again): first})
	})
	t.Run("an object guard cannot supply a double", func(t *testing.T) {
		t.Parallel()
		c := newKindsCase(t, 1)
		x := c.param()
		c.guard(0, OpObjectOf, x, 0)
		first := c.guard(0, OpUnboxF64, x, 0)
		again := c.guard(0, OpUnboxF64, x, 0)
		c.run(map[*Value]*Value{c.use(0, first): first, c.use(0, again): again})
		if again.Op != OpNumberF64 {
			t.Fatalf("the repeated number guard is %v", again.Op)
		}
	})
	t.Run("an Array is an object", func(t *testing.T) {
		c := newKindsCase(t, 1)
		x := c.param()
		a := c.guard(0, OpArrayOf, x, 0)
		o := c.guard(0, OpObjectOf, x, 0)
		i := c.guard(0, OpIndexedOf, x, 0)
		g := c.guard(0, OpArrayOf, x, ArrayOfArguments)
		c.run(map[*Value]*Value{c.use(0, o): a, c.use(0, i): a, c.use(0, g): a})
	})
	t.Run("an object is no Array", func(t *testing.T) {
		// The Array's guard checks; those after it take the object's
		// pointer, the first found.
		c := newKindsCase(t, 1)
		x := c.param()
		o := c.guard(0, OpObjectOf, x, 0)
		a := c.guard(0, OpArrayOf, x, 0)
		i := c.guard(0, OpIndexedOf, x, 0)
		a2 := c.guard(0, OpArrayOf, x, 0)
		c.run(map[*Value]*Value{c.use(0, a): a, c.use(0, i): o, c.use(0, a2): o})
	})
	t.Run("an indexed object may be a typed array", func(t *testing.T) {
		c := newKindsCase(t, 1)
		x := c.param()
		i := c.guard(0, OpIndexedOf, x, 0)
		a := c.guard(0, OpArrayOf, x, 0)
		o := c.guard(0, OpObjectOf, x, 0)
		c.run(map[*Value]*Value{c.use(0, a): a, c.use(0, o): i})
	})
	t.Run("an arguments object is no Array", func(t *testing.T) {
		c := newKindsCase(t, 1)
		x := c.param()
		g := c.guard(0, OpArrayOf, x, ArrayOfArguments)
		a := c.guard(0, OpArrayOf, x, 0)
		c.run(map[*Value]*Value{c.use(0, a): a})
		_ = g
	})
	t.Run("a try finds nothing", func(t *testing.T) {
		c := newKindsCase(t, 1)
		x := c.param()
		try := c.guard(0, OpObjectOf, x, ObjectOfTry)
		o := c.guard(0, OpObjectOf, x, 0)
		try2 := c.guard(0, OpObjectOf, x, ObjectOfTry)
		c.run(map[*Value]*Value{c.use(0, o): o, c.use(0, try2): try2})
		_ = try
	})
	t.Run("objects and numbers are initialized", func(t *testing.T) {
		c := newKindsCase(t, 1)
		x, y := c.param(), c.param()
		c.guard(0, OpObjectOf, x, 0)
		c.guard(0, OpUnboxF64, y, 0)
		ix, iy := c.guard(0, OpCheckInit, x, 0), c.guard(0, OpCheckInit, y, 0)
		c.known(map[*Value]bool{ix: true, iy: true})
	})
}

// A merge knows a value of every kind a predecessor leaves it, the kinds
// met by union: a fact every predecessor knows holds after them, a guard
// of it checking nothing, where no guard of the value dominates it to
// take the pointer of. Calls change no value's kind, and a loop's header
// keeps them all.
func TestFactsKindsMet(t *testing.T) {
	diamond := func(t *testing.T) kindsCase {
		return newKindsCase(t, 4, [2]int{0, 1}, [2]int{0, 2}, [2]int{1, 3}, [2]int{2, 3})
	}
	t.Run("both arms", func(t *testing.T) {
		c := diamond(t)
		x := c.param()
		c.guard(1, OpArrayOf, x, 0)
		c.guard(2, OpArrayOf, x, 0)
		a := c.guard(3, OpArrayOf, x, 0)
		o := c.guard(3, OpObjectOf, x, 0)
		c.run(map[*Value]*Value{c.use(3, o): a})
		if !a.Known {
			t.Errorf("%v checks still", a)
		}
	})
	t.Run("the arms' union", func(t *testing.T) {
		c := diamond(t)
		x := c.param()
		c.guard(1, OpArrayOf, x, 0)
		c.guard(2, OpIndexedOf, x, 0)
		i := c.guard(3, OpIndexedOf, x, 0)
		a := c.guard(3, OpArrayOf, x, 0)
		c.known(map[*Value]bool{i: true, a: false})
	})
	t.Run("one arm only", func(t *testing.T) {
		c := diamond(t)
		x := c.param()
		c.guard(1, OpArrayOf, x, 0)
		o := c.guard(3, OpObjectOf, x, 0)
		c.known(map[*Value]bool{o: false})
	})
	t.Run("an arm with no block of its own", func(t *testing.T) {
		// 0 -> 1 -> 2, 0 -> 2: what 0 knows and 1 finds.
		c := newKindsCase(t, 3, [2]int{0, 1}, [2]int{0, 2}, [2]int{1, 2})
		x, y := c.param(), c.param()
		c.guard(0, OpObjectOf, y, 0)
		c.guard(1, OpArrayOf, x, 0)
		c.guard(1, OpArrayOf, y, 0)
		ox, oy, ay := c.guard(2, OpObjectOf, x, 0), c.guard(2, OpCheckInit, y, 0), c.guard(2, OpArrayOf, y, 0)
		c.known(map[*Value]bool{ox: false, oy: true, ay: false})
	})
	t.Run("numbers", func(t *testing.T) {
		c := diamond(t)
		x := c.param()
		c.guard(1, OpUnboxF64, x, 0)
		c.guard(2, OpUnboxF64, x, 0)
		u := c.guard(3, OpUnboxF64, x, 0)
		c.known(map[*Value]bool{u: true})
		if u.State != nil || u.Type != Float64 {
			t.Errorf("%v: state %v, type %v", u, u.State, u.Type)
		}
	})
	t.Run("deep arms", func(t *testing.T) {
		// 0 -> 1 -> 2 -> 4, 0 -> 3 -> 4: a deeper arm's facts are what its
		// own block found, not what its dominator did.
		for _, in2 := range []bool{false, true} {
			c := newKindsCase(t, 5, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 4}, [2]int{0, 3}, [2]int{3, 4})
			x := c.param()
			at := 1
			if in2 {
				at = 2
			}
			c.guard(at, OpArrayOf, x, 0)
			c.guard(3, OpArrayOf, x, 0)
			a := c.guard(4, OpArrayOf, x, 0)
			c.known(map[*Value]bool{a: in2})
		}
	})
	t.Run("calls", func(t *testing.T) {
		c := diamond(t)
		x := c.param()
		c.guard(1, OpArrayOf, x, 0)
		c.call(1, GoCall)
		c.guard(2, OpArrayOf, x, 0)
		c.call(3, GoCall)
		a := c.guard(3, OpArrayOf, x, 0)
		c.known(map[*Value]bool{a: true})
	})
	t.Run("a loop", func(t *testing.T) {
		// 0 -> 1, 0 -> 2 -> 3 -> 4 -> 3, 1 -> 3, 3 -> 5: a loop after the
		// arms, whose body calls.
		c := newKindsCase(t, 6, [2]int{0, 1}, [2]int{0, 2}, [2]int{1, 3}, [2]int{2, 3}, [2]int{3, 4}, [2]int{4, 3}, [2]int{3, 5})
		x := c.param()
		c.guard(1, OpArrayOf, x, 0)
		c.guard(2, OpArrayOf, x, 0)
		c.call(4, GoCall)
		in, after := c.guard(4, OpObjectOf, x, 0), c.guard(5, OpArrayOf, x, 0)
		c.known(map[*Value]bool{in: true, after: true})
	})
	t.Run("an object's shape, of two guards of it", func(t *testing.T) {
		c := diamond(t)
		x := c.param()
		p1, p2 := c.guard(1, OpObjectOf, x, 0), c.guard(2, OpObjectOf, x, 0)
		c.read(1, p1, shape1, false)
		c.read(2, p2, shape1, false)
		p3 := c.guard(3, OpObjectOf, x, 0)
		r := c.read(3, p3, shape1, true)
		c.known(map[*Value]bool{p3: true, r: true})
	})
}

// A branch on typeof tells what its value is on each edge: of the type's
// kinds where it is of the type, of none surely of it where it is not.
func TestFactsKindsTypeof(t *testing.T) {
	branch := func(t *testing.T, ty int, not bool) (kindsCase, *Value) {
		c := newKindsCase(t, 3, [2]int{0, 1}, [2]int{0, 2})
		x := c.param()
		c.branch(0, x, ty, not)
		return c, x
	}
	t.Run("a function", func(t *testing.T) {
		c, x := branch(t, ir.TypeFunction, false)
		yes, no := c.guard(1, OpObjectOf, x, 0), c.guard(2, OpObjectOf, x, 0)
		c.known(map[*Value]bool{yes: true, no: false})
	})
	t.Run("not a function", func(t *testing.T) {
		c, x := branch(t, ir.TypeFunction, true)
		yes, no := c.guard(1, OpObjectOf, x, 0), c.guard(2, OpObjectOf, x, 0)
		c.known(map[*Value]bool{yes: false, no: true})
	})
	t.Run("an object may be null", func(t *testing.T) {
		c, x := branch(t, ir.TypeObject, false)
		yes, init := c.guard(1, OpObjectOf, x, 0), c.guard(1, OpCheckInit, x, 0)
		c.known(map[*Value]bool{yes: false, init: true})
	})
	t.Run("a number", func(t *testing.T) {
		c, x := branch(t, ir.TypeNumber, false)
		yes, no := c.guard(1, OpUnboxF64, x, 0), c.guard(2, OpUnboxF64, x, 0)
		c.known(map[*Value]bool{yes: true, no: false})
	})
	t.Run("undefined may be an object", func(t *testing.T) {
		c, x := branch(t, ir.TypeUndefined, true)
		no := c.guard(2, OpObjectOf, x, 0)
		c.known(map[*Value]bool{no: false})
	})
	t.Run("a typeof whose answer is known is counted", func(t *testing.T) {
		c := newKindsCase(t, 1)
		x := c.param()
		c.guard(0, OpArrayOf, x, 0)
		is := c.f.newValue(c.blocks[0], OpTypeIs, Bool, x)
		is.Index = ir.TypeObject
		knownFacts(c.f, dominators(c.f))
		if c.f.FactCounts.Types != 1 {
			t.Errorf("typeof answers known: %d, want 1", c.f.FactCounts.Types)
		}
	})
}
