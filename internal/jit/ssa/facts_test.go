package ssa

import "testing"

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
		if v.ShapeKnown != known {
			c.t.Errorf("%v (%v of %v, shape %#x, in b%d): ShapeKnown %v, want %v", v, v.Op, v.Args[0], v.Const.Bits, v.Block.ID, v.ShapeKnown, known)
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
		c.call(2, GoMath)
		c.read(1, o, shape1, true)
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
		c.call(4, GoMath)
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

// A back edge from a block its header does not dominate makes a loop the
// forest calls irreducible, whose summary kills everything.
func TestFactsIrreducible(t *testing.T) {
	// 0 -> 1, 0 -> 2 -> 3 (header) -> 4 -> 3, 1 -> 4: 4 is entered from 1
	// as well as from the header.
	c := newFactsCase(t, 5, [2]int{0, 1}, [2]int{0, 2}, [2]int{2, 3}, [2]int{3, 4}, [2]int{4, 3}, [2]int{1, 4})
	o := c.obj(0)
	c.read(0, o, shape1, false)
	c.read(3, o, shape1, false)
	c.check()
	var lf loopForest
	lf.build(c.f, dominators(c.f))
	if len(lf.irreducible) != 1 || !lf.irreducible[0] {
		t.Errorf("irreducible %v, want [true]", lf.irreducible)
	}
}

// What the walk knows at a block entered from Go -- the code's start, a
// loop's for on-stack replacement, a handler's -- is nothing, and at a
// block that one enters as well as code that runs before it, nothing too.
func TestFactsEntries(t *testing.T) {
	t.Run("handler", func(t *testing.T) {
		// 0 -> 1 -> 3; 2, a handler's entry, -> 3.
		c := newFactsCase(t, 4, [2]int{0, 1}, [2]int{1, 3}, [2]int{2, 3})
		c.f.Entries = append(c.f.Entries, Entry{Block: c.blocks[2]})
		o := c.obj(0)
		c.read(0, o, shape1, false)
		c.read(1, o, shape1, true)
		c.read(3, o, shape1, false)
		c.check()
	})
	t.Run("on-stack replacement", func(t *testing.T) {
		// 0, the header's entry, -> 1 (header) -> 2 -> 1; 1 -> 3: the
		// code compiled for a loop, entered at its header alone.
		c := newFactsCase(t, 4, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 1}, [2]int{1, 3})
		c.f.Entries[0].OSR = true
		o, p := c.obj(0), c.obj(0)
		c.read(1, o, shape1, false)
		c.read(2, o, shape1, true)
		c.read(2, p, shape2, false)
		c.add(2, c.obj(2), shape3, shape1)
		c.read(3, o, shape1, true)
		c.read(3, p, shape2, false)
		c.check()
	})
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
