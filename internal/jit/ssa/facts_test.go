package ssa

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// link makes an edge from a to b; one to a block no later than a is a back
// edge, b a loop's header.
func link(a, b *Block) {
	a.Succs = append(a.Succs, b)
	b.Preds = append(b.Preds, a)
	b.Backedge = append(b.Backedge, a.ID >= b.ID)
	if a.ID >= b.ID {
		b.LoopHeader = true
	}
}

// factsCase builds a Func for knownFacts' tests: blocks, entered at the
// first, and the operations each test asks of them, with what each
// should find.
type factsCase struct {
	t      *testing.T
	f      *Func
	blocks []*Block
	want   map[*Value]bool
}

// newFactsCase makes n blocks and the edges, pairs of block indexes; the
// first block is the function's entry.
func newFactsCase(t *testing.T, n int, edges ...[2]int) *factsCase {
	c := &factsCase{t: t, f: &Func{ThisSlot: -1}, want: map[*Value]bool{}}
	for i := range n {
		c.blocks = append(c.blocks, c.f.newBlock(i))
	}
	c.f.Entries = []Entry{{Block: c.blocks[0]}}
	for _, e := range edges {
		link(c.blocks[e[0]], c.blocks[e[1]])
	}
	return c
}

// obj is an object made in block i.
func (c *factsCase) obj(i int) *Value {
	b := c.blocks[i]
	return c.f.newValue(b, OpObjectOf, Ptr, c.f.newValue(b, OpConst, Tagged))
}

// read is a read of o of shape in block i, which should find the shape
// known or not.
func (c *factsCase) read(i int, o *Value, shape uint64, known bool) *Value {
	v := c.f.newValue(c.blocks[i], OpPropRead, Float64, o)
	v.Const.Bits = shape
	c.want[v] = known
	return v
}

// call is a call of Go op in block i.
func (c *factsCase) call(i int, op GoOp) *Value {
	v := c.f.newValue(c.blocks[i], OpCall, Tagged)
	v.IC = &InlineCache{Calls: []*CallSite{{Go: op}}}
	return v
}

// add is a write in block i adding a property to o, from shape from to
// next.
func (c *factsCase) add(i int, o *Value, from, next uint64) *Value {
	v := c.f.newValue(c.blocks[i], OpPropWrite, None, o, c.f.newValue(c.blocks[i], OpConst, Tagged))
	v.IC = &InlineCache{Add: &PropertyAdd{From: uintptr(from), Next: uintptr(next)}}
	return v
}

// check runs knownFacts and compares.
func (c *factsCase) check() {
	c.t.Helper()
	knownFacts(c.f, dominators(c.f))
	for v, known := range c.want {
		if v.Known != known {
			c.t.Errorf("%v (%v of %v, shape %#x, in b%d): Known %v, want %v", v, v.Op, v.Args[0], v.Const.Bits, v.Block.ID, v.Known, known)
		}
	}
}

const (
	shape1 = 0x1000
	shape2 = 0x2000
	shape3 = 0x3000
)

// A merge knows what every path to it leaves known: what its dominator
// knew and no path changed, and what each predecessor found again.
func TestFactsMerges(t *testing.T) {
	// 0 -> 1, 2 -> 3: a diamond.
	diamond := func(t *testing.T) *factsCase {
		return newFactsCase(t, 4, [2]int{0, 1}, [2]int{0, 2}, [2]int{1, 3}, [2]int{2, 3})
	}
	t.Run("dominator", func(t *testing.T) {
		c := diamond(t)
		o, p := c.obj(0), c.obj(0)
		c.read(0, o, shape1, false)
		c.read(0, p, shape2, false)
		c.read(1, o, shape1, true)
		c.read(2, p, shape2, true)
		c.read(3, o, shape1, true)
		c.read(3, p, shape2, true)
		c.check()
	})
	t.Run("one arm forgets", func(t *testing.T) {
		c := diamond(t)
		o := c.obj(0)
		c.read(0, o, shape1, false)
		c.call(1, GoCall)
		c.read(3, o, shape1, false)
		c.check()
	})
	t.Run("one arm finds again", func(t *testing.T) {
		c := diamond(t)
		o := c.obj(0)
		c.read(0, o, shape1, false)
		c.call(1, GoCall)
		c.read(1, o, shape1, false)
		c.read(3, o, shape1, true)
		c.check()
	})
	t.Run("both arms find", func(t *testing.T) {
		c := diamond(t)
		o := c.obj(0)
		c.read(1, o, shape1, false)
		c.read(2, o, shape1, false)
		c.read(3, o, shape1, true)
		c.check()
	})
	t.Run("one arm finds", func(t *testing.T) {
		c := diamond(t)
		o := c.obj(0)
		c.read(1, o, shape1, false)
		c.read(3, o, shape1, false)
		c.check()
	})
	t.Run("arms disagree", func(t *testing.T) {
		c := diamond(t)
		o := c.obj(0)
		c.read(1, o, shape1, false)
		c.read(2, o, shape2, false)
		c.read(3, o, shape1, false)
		c.read(3, o, shape2, false)
		c.check()
	})
	t.Run("both arms forget and find again", func(t *testing.T) {
		c := diamond(t)
		o := c.obj(0)
		c.read(0, o, shape1, false)
		c.call(1, GoCall)
		c.read(1, o, shape1, false)
		c.call(2, GoLeaf)
		c.read(2, o, shape1, false)
		c.read(3, o, shape1, true)
		c.check()
	})
	t.Run("a transition forgets its shape alone", func(t *testing.T) {
		c := diamond(t)
		o, p, q := c.obj(0), c.obj(0), c.obj(0)
		c.read(0, o, shape1, false)
		c.read(0, p, shape2, false)
		c.add(1, q, shape2, shape3)
		c.read(1, q, shape3, true)
		c.read(3, o, shape1, true)
		c.read(3, p, shape2, false)
		c.read(3, q, shape3, false)
		c.check()
	})
	t.Run("a megamorphic write forgets every shape", func(t *testing.T) {
		c := diamond(t)
		o := c.obj(0)
		c.read(0, o, shape1, false)
		w := c.f.newValue(c.blocks[2], OpPropWrite, Bool, c.obj(0), c.f.newValue(c.blocks[2], OpConst, Tagged))
		w.IC = &InlineCache{Mega: true}
		c.read(3, o, shape1, false)
		c.check()
	})
	// 0 -> 1 -> 2, 0 -> 2: an if with no else, its dominator a
	// predecessor of the merge.
	t.Run("if", func(t *testing.T) {
		c := newFactsCase(t, 3, [2]int{0, 1}, [2]int{0, 2}, [2]int{1, 2})
		o, p := c.obj(0), c.obj(0)
		c.read(0, o, shape1, false)
		c.read(0, p, shape2, false)
		c.call(1, GoCall)
		c.read(1, o, shape1, false)
		c.read(2, o, shape1, true)
		c.read(2, p, shape2, false)
		c.check()
	})
	t.Run("if finds what its dominator did not know", func(t *testing.T) {
		c := newFactsCase(t, 3, [2]int{0, 1}, [2]int{0, 2}, [2]int{1, 2})
		o := c.obj(0)
		c.read(1, o, shape1, false)
		c.read(2, o, shape1, false)
		c.check()
	})
	// 0 -> 1, 2; 1 -> 3, 4 -> 5; 2 -> 5; 5 the outer merge, 1's arm a
	// diamond of its own, whose arm 4 forgets.
	t.Run("deep arm", func(t *testing.T) {
		c := newFactsCase(t, 6, [2]int{0, 1}, [2]int{0, 2}, [2]int{1, 3}, [2]int{1, 4}, [2]int{3, 5}, [2]int{4, 5}, [2]int{2, 5})
		o, p := c.obj(0), c.obj(0)
		c.read(0, o, shape1, false)
		c.read(0, p, shape2, false)
		c.call(4, GoCall)
		c.read(4, p, shape2, false)
		c.read(2, p, shape2, true)
		c.read(5, o, shape1, false)
		c.check()
	})
	// Three predecessors, one of them the dominator.
	t.Run("switch", func(t *testing.T) {
		c := newFactsCase(t, 4, [2]int{0, 1}, [2]int{0, 2}, [2]int{0, 3}, [2]int{1, 3}, [2]int{2, 3})
		o, p := c.obj(0), c.obj(0)
		c.read(0, o, shape1, false)
		c.call(1, GoCall)
		c.read(1, o, shape1, false)
		c.read(1, p, shape2, false)
		c.read(2, p, shape2, false)
		c.read(3, o, shape1, true)
		c.read(3, p, shape2, false)
		c.check()
	})
}

// A loop's header knows what the loop is entered knowing that its body
// does not change, and its body and its exit what the header does.
func TestFactsLoops(t *testing.T) {
	// 0 -> 1 (header) -> 2 (body) -> 1; 1 -> 3 (exit).
	loop := func(t *testing.T) *factsCase {
		return newFactsCase(t, 4, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 1}, [2]int{1, 3})
	}
	t.Run("untouched", func(t *testing.T) {
		c := loop(t)
		o, p := c.obj(0), c.obj(0)
		c.read(0, o, shape1, false)
		c.add(2, p, shape2, shape3)
		c.read(1, o, shape1, true)
		c.read(2, o, shape1, true)
		c.read(3, o, shape1, true)
		c.check()
	})
	t.Run("transition", func(t *testing.T) {
		c := loop(t)
		o, p := c.obj(0), c.obj(0)
		c.read(0, o, shape1, false)
		c.read(0, p, shape2, false)
		c.add(2, c.obj(2), shape2, shape3)
		c.read(1, o, shape1, true)
		c.read(1, p, shape2, false)
		c.read(3, p, shape2, true)
		c.check()
	})
	t.Run("call", func(t *testing.T) {
		c := loop(t)
		o := c.obj(0)
		c.read(0, o, shape1, false)
		c.read(1, o, shape1, false)
		c.read(2, o, shape1, true)
		c.call(2, GoCall)
		c.read(2, o, shape1, false)
		c.read(3, o, shape1, true)
		c.check()
	})
	t.Run("safe call", func(t *testing.T) {
		c := loop(t)
		o := c.obj(0)
		c.read(0, o, shape1, false)
		c.call(2, GoAdd)
		c.read(1, o, shape1, true)
		c.check()
	})
	// A scope's end closes captured locals' cells and touches no object.
	t.Run("scope end", func(t *testing.T) {
		c := loop(t)
		o := c.obj(0)
		c.read(0, o, shape1, false)
		c.read(1, o, shape1, true)
		c.call(2, GoClose)
		c.read(2, o, shape1, true)
		c.read(3, o, shape1, true)
		c.check()
	})
	t.Run("found in the body", func(t *testing.T) {
		c := loop(t)
		o := c.obj(0)
		c.read(1, o, shape1, false)
		c.read(2, o, shape1, true)
		c.read(3, o, shape1, true)
		c.check()
	})
	t.Run("found at the body's end", func(t *testing.T) {
		c := loop(t)
		o := c.obj(0)
		c.read(2, o, shape1, false)
		c.read(3, o, shape1, false)
		c.check()
	})
	// 0 -> 1 (outer) -> 2 (inner) -> 3 -> 2; 2 -> 4 -> 1; 1 -> 5.
	nested := func(t *testing.T) *factsCase {
		return newFactsCase(t, 6, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 3}, [2]int{3, 2}, [2]int{2, 4}, [2]int{4, 1}, [2]int{1, 5})
	}
	t.Run("nested untouched", func(t *testing.T) {
		c := nested(t)
		o := c.obj(0)
		c.read(0, o, shape1, false)
		c.call(4, GoAdd)
		c.read(1, o, shape1, true)
		c.read(3, o, shape1, true)
		c.read(4, o, shape1, true)
		c.read(5, o, shape1, true)
		c.check()
	})
	t.Run("inner call", func(t *testing.T) {
		c := nested(t)
		o, p := c.obj(0), c.obj(0)
		c.read(0, o, shape1, false)
		c.read(1, p, shape2, false)
		c.call(3, GoCall)
		c.read(1, o, shape1, false)
		c.read(2, p, shape2, false)
		c.read(4, o, shape1, false)
		c.read(5, o, shape1, true)
		c.check()
	})
	t.Run("outer transition", func(t *testing.T) {
		c := nested(t)
		o, p := c.obj(0), c.obj(0)
		c.read(0, o, shape1, false)
		c.read(0, p, shape2, false)
		c.add(4, c.obj(4), shape1, shape3)
		c.read(1, o, shape1, false)
		c.read(1, p, shape2, true)
		c.read(3, o, shape1, true)
		c.read(3, p, shape2, true)
		c.check()
	})
	// 0 -> 1 (header) -> 2 -> 3 -> 4 (latch) -> 1, 2 -> 4, 2 -> 5 (break)
	// -> 6, 1 -> 6: a body of an if and a break, which does not reach the
	// back edge.
	t.Run("break", func(t *testing.T) {
		c := newFactsCase(t, 7, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 3}, [2]int{3, 4}, [2]int{2, 4}, [2]int{4, 1}, [2]int{2, 5}, [2]int{5, 6}, [2]int{1, 6})
		o := c.obj(0)
		c.read(0, o, shape1, false)
		c.call(5, GoCall)
		c.read(1, o, shape1, true)
		c.read(4, o, shape1, true)
		c.read(6, o, shape1, false)
		c.check()
	})
	// 0 -> 1 (header) -> 2 -> 1, 2 -> 3 -> 1; 1 -> 4: a loop of two back
	// edges, one of whose blocks calls.
	t.Run("two back edges", func(t *testing.T) {
		c := newFactsCase(t, 5, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 1}, [2]int{2, 3}, [2]int{3, 1}, [2]int{1, 4})
		o := c.obj(0)
		c.read(0, o, shape1, false)
		c.call(3, GoCall)
		c.read(1, o, shape1, false)
		c.read(2, o, shape1, true)
		c.check()
	})
}

// An edge the builder marked a loop's (Block's Backedge) from the block
// before its target in the blocks' order is a forward edge: the target,
// of that one predecessor, is no loop's header, and knows what the block
// before it ends knowing -- but what its own call kills.
func TestFactsMarkedForward(t *testing.T) {
	c := newFactsCase(t, 4, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 3})
	c.blocks[1].LoopHeader, c.blocks[1].Backedge[0] = true, true
	o, p := c.obj(0), c.obj(0)
	c.read(0, o, shape1, false)
	c.read(0, p, shape2, false)
	c.read(1, o, shape1, true)
	c.read(1, p, shape2, true)
	c.add(1, c.obj(1), shape2, shape3)
	c.read(1, p, shape2, false)
	c.read(2, o, shape1, true)
	c.read(2, p, shape2, true)
	c.read(3, o, shape1, true)
	c.check()
}

// A cycle entered at two blocks closes with no back edge -- neither
// dominates the other -- and is no loop of the forest's: the walk, which
// meets a predecessor at the first it enters before entering it, knows
// nothing there.
func TestFactsIrreducible(t *testing.T) {
	// 0 -> 1, 0 -> 2 -> 3 -> 4 -> 3, 1 -> 4: 3 and 4 each enter the other.
	c := newFactsCase(t, 5, [2]int{0, 1}, [2]int{0, 2}, [2]int{2, 3}, [2]int{3, 4}, [2]int{4, 3}, [2]int{1, 4})
	o := c.obj(0)
	c.read(0, o, shape1, false)
	c.read(0, o, shape1, true)
	c.read(2, o, shape1, true)
	c.read(3, o, shape1, false)
	c.check()
	var lf loopForest
	lf.build(c.f, dominators(c.f))
	if len(lf.header) != 0 {
		t.Errorf("loops at %v, want none", lf.header)
	}
}

// The loop forest: each block's innermost loop, the loops' parents, and
// each loop's effects, its inner loops' included.
func TestLoopForest(t *testing.T) {
	// 0 -> 1 (outer) -> 2 (inner) -> 3 -> 2; 2 -> 4 -> 1; 1 -> 5 (a
	// second loop) -> 6 -> 5; 5 -> 7.
	c := newFactsCase(t, 8, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 3}, [2]int{3, 2}, [2]int{2, 4}, [2]int{4, 1}, [2]int{1, 5}, [2]int{5, 6}, [2]int{6, 5}, [2]int{5, 7})
	f := c.f
	dom := dominators(f)
	var lf loopForest
	lf.build(f, dom)
	if len(lf.header) != 3 {
		t.Fatalf("%d loops, want 3", len(lf.header))
	}
	loopAt := func(h int) int {
		for l, x := range lf.header {
			if int(x) == h {
				return l
			}
		}
		t.Fatalf("no loop at b%d", h)
		return -1
	}
	outer, inner, second := loopAt(1), loopAt(2), loopAt(5)
	for id, want := range []int{-1, outer, inner, inner, outer, second, second, -1} {
		if got := lf.loopOf(id); got != want {
			t.Errorf("b%d in loop %d, want %d", id, got, want)
		}
	}
	if int(lf.parent[inner])-1 != outer || lf.parent[outer] != 0 || lf.parent[second] != 0 {
		t.Errorf("parents %v, want inner's the outer, the others none", lf.parent)
	}
	own := map[int][]int32{3: {5}, 4: {6, 5}, 6: {7}}
	lf.summarize(f, 8, func(id int) []int32 { return own[id] })
	same := func(got []int32, want ...int32) bool {
		if len(got) != len(want) {
			return false
		}
		set := map[int32]bool{}
		for _, c := range got {
			set[c] = true
		}
		for _, c := range want {
			if !set[c] {
				return false
			}
		}
		return true
	}
	if got := lf.effects(inner); !same(got, 5) {
		t.Errorf("inner's effects %v, want [5]", got)
	}
	if got := lf.effects(outer); !same(got, 5, 6) {
		t.Errorf("outer's effects %v, want [5 6]", got)
	}
	if got := lf.effects(second); !same(got, 7) {
		t.Errorf("second's effects %v, want [7]", got)
	}
}

// loadsCase adds to factsCase the operations of loads and stores.
type loadsCase struct {
	*factsCase
}

func newLoadsCase(t *testing.T, n int, edges ...[2]int) loadsCase {
	return loadsCase{newFactsCase(t, n, edges...)}
}

// prop is a property operation op of o, of shape at index, in block i.
func (c loadsCase) prop(i int, op Op, t Type, o *Value, shape uint64, index int, args ...*Value) *Value {
	v := c.f.newValue(c.blocks[i], op, t, append([]*Value{o}, args...)...)
	v.Const.Bits, v.Index = shape, index
	return v
}

// num is a number made in block i, and box it boxed.
func (c loadsCase) num(i int) *Value {
	return c.f.newValue(c.blocks[i], OpConstF64, Float64)
}

func (c loadsCase) box(i int, x *Value) *Value {
	return c.f.newValue(c.blocks[i], OpBoxF64, Tagged, x)
}

// use is a value of block i that uses x, to see what replaced it.
func (c loadsCase) use(i int, x *Value) *Value {
	return c.f.newValue(c.blocks[i], OpNegF64, Float64, x)
}

// run runs the walk; want is, for each use, the value it should use after.
func (c loadsCase) run(want map[*Value]*Value) {
	c.t.Helper()
	knownFacts(c.f, dominators(c.f))
	for u, w := range want {
		if u.Args[0] != w {
			c.t.Errorf("%v uses %v (%v), want %v (%v)", u, u.Args[0], u.Args[0].Op, w, w.Op)
		}
	}
}

// A property read again is the value read before, or the value stored
// since, while nothing may have written its cell: no store to a cell of
// its shape and index, of any object, no store by a key, no call.
func TestFactsPropertyLoads(t *testing.T) {
	t.Run("read again", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		r1 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		r2 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.run(map[*Value]*Value{c.use(0, r1): r1, c.use(0, r2): r1})
		if c.f.FactCounts.Loads != 1 || c.f.FactCounts.Shapes != 1 {
			t.Errorf("counts %+v, want a load and a shape", c.f.FactCounts)
		}
	})
	t.Run("stored", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		x := c.num(0)
		c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.prop(0, OpPropWrite, None, o, shape1, 2, c.box(0, x))
		r := c.prop(0, OpPropRead, Float64, o, shape1, 2)
		c.run(map[*Value]*Value{c.use(0, r): x})
	})
	t.Run("another name", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o, p := c.obj(0), c.obj(0)
		r1 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.prop(0, OpPropRead, Float64, p, shape1, 0)
		c.prop(0, OpPropWrite, None, p, shape1, 0, c.box(0, c.num(0)))
		r2 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.prop(0, OpPropWrite, None, p, shape1, 1, c.box(0, c.num(0)))
		r3 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.run(map[*Value]*Value{c.use(0, r1): r1, c.use(0, r2): r2, c.use(0, r3): r2})
	})
	// Past a scope's end a property's value is what it was, and a captured
	// binding's is read again, of the cell it has now.
	t.Run("scope end", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		local := func() *Value {
			cell := c.f.newValue(c.blocks[0], OpUpvalueCell, Source)
			cell.Aux = 1
			return c.f.newValue(c.blocks[0], OpLoadCell, Tagged, cell)
		}
		r1 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		local1, local2 := local(), local()
		c.call(0, GoClose)
		r2 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		local3 := local()
		c.run(map[*Value]*Value{c.use(0, r2): r1, c.use(0, local2): local1, c.use(0, local3): local3})
	})
	t.Run("call", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		r1 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.call(0, GoAdd)
		r2 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.call(0, GoCall)
		r3 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.run(map[*Value]*Value{c.use(0, r2): r1, c.use(0, r3): r3})
	})
	t.Run("megamorphic store", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		r1 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		w := c.prop(0, OpPropWrite, None, c.obj(0), shape2, 3, c.box(0, c.num(0)))
		w.IC = &InlineCache{Mega: true}
		r2 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.run(map[*Value]*Value{c.use(0, r1): r1, c.use(0, r2): r2})
	})
	t.Run("global store", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		c.prop(0, OpPropRead, Float64, o, shape1, 0)
		g := c.f.newValue(c.blocks[0], OpGlobalCell, Source)
		w := c.f.newValue(c.blocks[0], OpPropWrite, None, g, c.box(0, c.num(0)))
		w.Global = true
		r2 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.run(map[*Value]*Value{c.use(0, r2): r2})
	})
	t.Run("cell", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		c1 := c.prop(0, OpPropCell, Source, o, shape1, 0)
		l1 := c.f.newValue(c.blocks[0], OpLoadCell, Tagged, c1)
		c2 := c.prop(0, OpPropCell, Source, o, shape1, 0)
		l2 := c.f.newValue(c.blocks[0], OpLoadCell, Tagged, c2)
		u1 := c.f.newValue(c.blocks[0], OpCheckInit, None, l2)
		c3 := c.prop(0, OpPropCell, Source, o, shape1, 0)
		u2 := c.f.newValue(c.blocks[0], OpCheckInit, None, c3)
		c.run(map[*Value]*Value{u1: l1, u2: c1})
	})
	// 0 -> 1, 2 -> 3: a diamond, one arm of which stores.
	t.Run("merge", func(t *testing.T) {
		c := newLoadsCase(t, 4, [2]int{0, 1}, [2]int{0, 2}, [2]int{1, 3}, [2]int{2, 3})
		o := c.obj(0)
		r1 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.prop(0, OpPropRead, Float64, o, shape1, 1)
		c.prop(2, OpPropWrite, None, c.obj(0), shape1, 1, c.box(2, c.num(2)))
		r3 := c.prop(3, OpPropRead, Float64, o, shape1, 0)
		r4 := c.prop(3, OpPropRead, Float64, o, shape1, 1)
		c.run(map[*Value]*Value{c.use(3, r3): r1, c.use(3, r4): r4})
	})
	// Entries 0 and 2; 0 -> 1, 2 -> 3 -> 1: block 1, an entry's merge, is
	// walked before 3, which reaches it from the later entry by a forward
	// edge, and 3's read, found again, is what 1's phi takes from it. The
	// phi had kept the read, taken out of its block: Parser.parseExpr's
	// compile in Octane's TypeScript, which the backend refused for it.
	t.Run("merge before a later entry's block", func(t *testing.T) {
		c := newLoadsCase(t, 4, [2]int{0, 1}, [2]int{2, 3})
		forward := func(a, b *Block) {
			a.Succs = append(a.Succs, b)
			b.Preds = append(b.Preds, a)
			b.Backedge = append(b.Backedge, false)
		}
		forward(c.blocks[3], c.blocks[1])
		c.f.Entries = append(c.f.Entries, Entry{Block: c.blocks[2]})
		x := c.num(0)
		o := c.obj(2)
		r1 := c.prop(2, OpPropRead, Float64, o, shape1, 0)
		r2 := c.prop(3, OpPropRead, Float64, o, shape1, 0)
		phi := c.f.newValue(c.blocks[1], OpPhi, Float64, x, r2)
		c.run(nil)
		if phi.Args[1] != r1 {
			t.Errorf("the phi takes %v (%v) from b3, want %v, the read found again", phi.Args[1], phi.Args[1].Op, r1)
		}
		for _, v := range c.blocks[3].Values {
			if v == r2 {
				t.Errorf("%v, found again, is still in b3", r2)
			}
		}
	})
	// 0 -> 1 (header) -> 2 -> 1; 1 -> 3: a loop that stores one cell.
	t.Run("loop", func(t *testing.T) {
		c := newLoadsCase(t, 4, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 1}, [2]int{1, 3})
		o := c.obj(0)
		r1 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.prop(0, OpPropRead, Float64, o, shape1, 1)
		r3 := c.prop(2, OpPropRead, Float64, o, shape1, 0)
		r4 := c.prop(2, OpPropRead, Float64, o, shape1, 1)
		c.prop(2, OpPropWrite, None, o, shape1, 1, c.box(2, c.num(2)))
		c.run(map[*Value]*Value{c.use(2, r3): r1, c.use(2, r4): r4})
	})
}

// An element or a length read again is the one read before, or the value
// an Array's store stored, while no element of any array was stored.
func TestFactsElementLoads(t *testing.T) {
	arr := func(c loadsCase, op Op) *Value {
		return c.f.newValue(c.blocks[0], op, Ptr, c.f.newValue(c.blocks[0], OpConst, Tagged))
	}
	t.Run("read again", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		a, i := arr(c, OpIndexedOf), c.num(0)
		r1 := c.f.newValue(c.blocks[0], OpElemRead, Float64, a, i)
		r2 := c.f.newValue(c.blocks[0], OpElemRead, Float64, a, i)
		// Another constant of the same index is the same element; one of
		// another, another.
		r3 := c.f.newValue(c.blocks[0], OpElemRead, Float64, a, c.num(0))
		one := c.num(0)
		one.Const.Bits = 0x3ff0000000000000
		r4 := c.f.newValue(c.blocks[0], OpElemRead, Float64, a, one)
		c.run(map[*Value]*Value{c.use(0, r2): r1, c.use(0, r3): r1, c.use(0, r4): r4})
	})
	t.Run("store between", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		a, b, i := arr(c, OpIndexedOf), arr(c, OpIndexedOf), c.num(0)
		c.f.newValue(c.blocks[0], OpElemRead, Float64, a, i)
		c.f.newValue(c.blocks[0], OpElemWrite, None, b, c.num(0), c.num(0))
		r2 := c.f.newValue(c.blocks[0], OpElemRead, Float64, a, i)
		c.run(map[*Value]*Value{c.use(0, r2): r2})
	})
	t.Run("a sort's write-back", func(t *testing.T) {
		// Go writes the sorted copy back to the array (GoNewArray's
		// NewArraySort and NewArrayFill), a call that changes no shape.
		c := newLoadsCase(t, 1)
		a, i := arr(c, OpArrayOf), c.num(0)
		c.f.newValue(c.blocks[0], OpElemRead, Float64, a, i)
		back := c.f.newValue(c.blocks[0], OpCall, Tagged, a.Args[0], c.f.newValue(c.blocks[0], OpConst, Tagged))
		back.IC = &InlineCache{Calls: []*CallSite{{Go: GoNewArray, Argc: NewArraySort | NewArrayFill}}}
		r := c.f.newValue(c.blocks[0], OpElemRead, Float64, a, i)
		c.run(map[*Value]*Value{c.use(0, r): r})
	})
	t.Run("forwarded into an Array", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		a, i, x := arr(c, OpArrayOf), c.num(0), c.num(0)
		c.f.newValue(c.blocks[0], OpElemWrite, None, a, i, x)
		r := c.f.newValue(c.blocks[0], OpElemRead, Float64, a, i)
		c.run(map[*Value]*Value{c.use(0, r): x})
	})
	t.Run("not into a typed array", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		a, i, x := arr(c, OpIndexedOf), c.num(0), c.num(0)
		c.f.newValue(c.blocks[0], OpElemWrite, None, a, i, x)
		r := c.f.newValue(c.blocks[0], OpElemRead, Float64, a, i)
		c.run(map[*Value]*Value{c.use(0, r): r})
	})
	t.Run("length", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		s := c.f.newValue(c.blocks[0], OpConst, Tagged)
		l1 := c.f.newValue(c.blocks[0], OpLength, Float64, s)
		l2 := c.f.newValue(c.blocks[0], OpLength, Float64, s)
		c.f.newValue(c.blocks[0], OpElemStore, None, arr(c, OpArrayOf), c.num(0), s)
		l3 := c.f.newValue(c.blocks[0], OpLength, Float64, s)
		c.run(map[*Value]*Value{c.use(0, l2): l1, c.use(0, l3): l3})
	})
	t.Run("cell", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		a, i := arr(c, OpArrayOf), c.num(0)
		v := c.f.newValue(c.blocks[0], OpConst, Tagged)
		c.f.newValue(c.blocks[0], OpElemStore, None, a, i, v)
		e := c.f.newValue(c.blocks[0], OpElemCell, Source, a, i)
		l := c.f.newValue(c.blocks[0], OpLoadCell, Tagged, e)
		u := c.f.newValue(c.blocks[0], OpCheckInit, None, l)
		c.run(map[*Value]*Value{u: v})
	})
}

func TestKnownFactsLoadElimination(t *testing.T) {
	t.Parallel()
	const shape1, shape2, shape3 = 0x1000, 0x2000, 0x3000

	t.Run("push preserves property facts", func(t *testing.T) {
		t.Parallel()
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		r1 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		arr := c.f.newValue(c.blocks[0], OpLoadSlot, Tagged)
		arrPtr := c.f.newValue(c.blocks[0], OpArrayOf, Ptr, arr)
		push := c.f.newValue(c.blocks[0], OpCall, Tagged, arr, c.f.newValue(c.blocks[0], OpConst, Tagged), c.f.newValue(c.blocks[0], OpBoxF64, Tagged, r1))
		push.IC = &InlineCache{Calls: []*CallSite{{Argc: 1, Method: true, Push: true}}}
		r2 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		_ = arrPtr
		c.run(map[*Value]*Value{c.use(0, r2): r1})
		if !push.Known {
			t.Errorf("push on known Array was not marked Known")
		}
	})

	t.Run("polymorphic read narrowed when concrete shape known", func(t *testing.T) {
		t.Parallel()
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		r1 := c.prop(0, OpPropRead, Float64, o, shape2, 1)
		poly := c.f.newValue(c.blocks[0], OpPropRead, Float64, o)
		poly.Const.Bits, poly.Index = shape1, 0
		poly.IC = &InlineCache{Cases: []PropertyCase{{Shape: shape2, Index: 1}}}
		c.run(map[*Value]*Value{c.use(0, poly): r1})
	})

	t.Run("property-adding write forwards stored value and preserves prefix slots", func(t *testing.T) {
		t.Parallel()
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		x := c.num(0)
		y := c.num(0)
		bx := c.box(0, x)
		by := c.box(0, y)
		w1 := c.f.newValue(c.blocks[0], OpPropWrite, None, o, bx)
		w1.IC = &InlineCache{Add: &PropertyAdd{From: shape1, Next: shape2, Slot: 1}}
		w2 := c.f.newValue(c.blocks[0], OpPropWrite, None, o, by)
		w2.IC = &InlineCache{Add: &PropertyAdd{From: shape2, Next: shape3, Slot: 2}}
		rx := c.prop(0, OpPropRead, Float64, o, shape3, 0)
		ry := c.prop(0, OpPropRead, Float64, o, shape3, 1)
		c.run(map[*Value]*Value{c.use(0, rx): x, c.use(0, ry): y})
	})

	t.Run("a tagged read of a known number needs no cell", func(t *testing.T) {
		t.Parallel()
		c := newLoadsCase(t, 2, [2]int{0, 1})
		o := c.obj(0)
		first := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		cell := c.prop(1, OpPropCell, Source, o, shape1, 0)
		load := c.f.newValue(c.blocks[1], OpLoadCell, Tagged, cell)
		load.Shadow = cell
		c.run(nil)
		if load.Op != OpBoxF64 || load.Args[0] != first || load.Shadow != nil {
			t.Fatalf("read is %v of %v with shadow %v, want the first number boxed", load.Op, load.Args, load.Shadow)
		}
		c.blocks[1].Control = load
		removeDead(c.f)
		if slices.Contains(c.blocks[1].Values, cell) || !slices.Contains(c.blocks[0].Values, first) {
			t.Fatal("the earlier read alone should check the shape")
		}
	})

	t.Run("an alias can replace the number", func(t *testing.T) {
		t.Parallel()
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.prop(0, OpPropWrite, None, c.obj(0), shape1, 0, c.f.newValue(c.blocks[0], OpConst, Tagged))
		cell := c.prop(0, OpPropCell, Source, o, shape1, 0)
		load := c.f.newValue(c.blocks[0], OpLoadCell, Tagged, cell)
		load.Shadow = cell
		c.run(nil)
		if load.Op != OpLoadCell || load.Shadow != cell {
			t.Fatal("a tagged read past a possible write used the old number")
		}
	})

	t.Run("cross-rep OpPropRead forwards to OpUnboxF64 of OpLoadCell", func(t *testing.T) {
		t.Parallel()
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		r1 := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		cell := c.prop(0, OpPropCell, Source, o, shape1, 0)
		load := c.f.newValue(c.blocks[0], OpLoadCell, Tagged, cell)
		unbox := c.f.newValue(c.blocks[0], OpUnboxF64, Float64, load)
		c.run(map[*Value]*Value{c.use(0, unbox): r1})
	})

	t.Run("megamorphic read reused until property write", func(t *testing.T) {
		t.Parallel()
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		m1 := c.f.newValue(c.blocks[0], OpPropRead, Float64, o)
		m1.Key = 77
		m1.IC = &InlineCache{Mega: true}
		m2 := c.f.newValue(c.blocks[0], OpPropRead, Float64, o)
		m2.Key = 77
		m2.IC = &InlineCache{Mega: true}
		c.prop(0, OpPropWrite, None, c.obj(0), shape1, 0, c.f.newValue(c.blocks[0], OpConst, Tagged))
		m3 := c.f.newValue(c.blocks[0], OpPropRead, Float64, o)
		m3.Key = 77
		m3.IC = &InlineCache{Mega: true}
		c.run(map[*Value]*Value{c.use(0, m2): m1, c.use(0, m3): m3})
	})

	t.Run("setProperty normalizes empty cases slice to nil", func(t *testing.T) {
		t.Parallel()
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		x := c.num(0)
		r := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		w := c.f.newValue(c.blocks[0], OpPropWrite, None, o, c.box(0, x))
		w.Const.Bits, w.Index = uint64(shape1), 0
		cases := []PropertyCase{{Shape: shape1, Index: 0}}
		c.f.setProperty(w, nil, cases[1:], nil, nil)
		if w.Cases() != nil {
			t.Fatalf("empty cases slice was not normalized to nil: %#v", w.Cases())
		}
		if w.IC != nil {
			t.Fatalf("empty setProperty allocated IC: %#v", w.IC)
		}
		c.run(map[*Value]*Value{c.use(0, r): r})
		if !w.Known {
			t.Fatalf("expected monomorphic write after matching read to be Known")
		}
	})
}

func TestFactsOptionalShape(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"null", "undefined", "reversed", "unknown", "call", "add", "after"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newFactsCase(t, 4, [2]int{0, 1}, [2]int{0, 2}, [2]int{1, 3}, [2]int{2, 3})
			word := c.f.newValue(c.blocks[0], OpLoadSlot, Tagged)
			obj := c.f.newValue(c.blocks[1], OpObjectOf, Ptr, word)
			c.read(1, obj, shape1, false)
			other := c.f.newValue(c.blocks[2], OpConst, Tagged)
			other.Const.Kind = ir.Null
			switch name {
			case "undefined":
				other.Const.Kind = ir.Undefined
			case "reversed":
				c.blocks[3].Preds[0], c.blocks[3].Preds[1] = c.blocks[2], c.blocks[1]
				word, other = other, word
			case "unknown":
				other.Op = OpLoadSlot
				other.Index = 1
			case "call":
				c.call(1, GoCall)
			case "add":
				c.add(1, obj, shape1, shape2)
			}
			phi := c.f.newValue(c.blocks[3], OpPhi, Tagged, word, other)
			if name == "after" {
				c.call(3, GoCall)
			}
			guard := c.f.newValue(c.blocks[3], OpObjectOf, Ptr, phi)
			c.read(3, guard, shape1, name == "null" || name == "undefined" || name == "reversed")
			c.check()
			if guard.Known {
				t.Fatal("a nullable receiver still needs its object guard")
			}
		})
	}
}
