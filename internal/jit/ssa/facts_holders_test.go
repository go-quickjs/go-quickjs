package ssa

import "testing"

// A holder read checks its object's shape and each holder's (Holders);
// one whose object and holders are known to be of those shapes checks
// nothing, its cell the one found before and the value there the one read
// before, until something changes a holder's shape -- a transition from
// it, a call -- or writes the cell -- a write to the prototype's property,
// as to any object of its shape.
func TestFactsHolders(t *testing.T) {
	const (
		proto  = 0x7000 // the prototype's address
		pshape = 0x8000 // its shape
	)
	// read is a read of o's method through the prototype, in block i: its
	// cell, and the value there.
	read := func(c loadsCase, i int, o *Value) (*Value, *Value) {
		cell := c.prop(i, OpPropCell, Source, o, shape1, 2)
		cell.IC = &InlineCache{Holders: &HolderChain{Holders: [2]Holder{{Object: proto, Shape: pshape}}}}
		return cell, c.f.newValue(c.blocks[i], OpLoadCell, Tagged, cell)
	}
	t.Run("found again", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		cell, x := read(c, 0, o)
		cell2, y := read(c, 0, o)
		own := c.prop(0, OpPropRead, Float64, o, shape1, 0)
		c.want[own] = true
		u, w := c.use(0, y), c.use(0, cell2)
		c.run(map[*Value]*Value{u: x, w: cell})
		if !own.Known {
			t.Errorf("an own read after the holder read checks its shape again")
		}
		if c.f.FactCounts.Holders != 1 || c.f.FactCounts.HolderChecks != 1 {
			t.Errorf("counts %+v, want one holder read known and one checking", c.f.FactCounts)
		}
	})
	t.Run("the prototype written", func(t *testing.T) {
		// A write of the prototype's property, through any object of its
		// shape: the cell is the one found before, its value not.
		c := newLoadsCase(t, 1)
		o, p := c.obj(0), c.obj(0)
		cell, _ := read(c, 0, o)
		c.prop(0, OpPropWrite, None, p, pshape, 2, c.box(0, c.num(0)))
		cell2, y := read(c, 0, o)
		u, w := c.use(0, y), c.use(0, cell2)
		c.run(map[*Value]*Value{u: y, w: cell})
	})
	t.Run("another property of the prototype written", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o, p := c.obj(0), c.obj(0)
		_, x := read(c, 0, o)
		c.prop(0, OpPropWrite, None, p, pshape, 3, c.box(0, c.num(0)))
		_, y := read(c, 0, o)
		c.run(map[*Value]*Value{c.use(0, y): x})
	})
	t.Run("a transition of the prototype", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o, p := c.obj(0), c.obj(0)
		read(c, 0, o)
		c.add(0, p, pshape, pshape+0x100)
		cell2, y := read(c, 0, o)
		c.run(map[*Value]*Value{c.use(0, y): y, c.use(0, cell2): cell2})
		if cell2.Known {
			t.Errorf("a read after its holder's transition checks nothing")
		}
	})
	t.Run("a call", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		read(c, 0, o)
		c.call(0, GoCall)
		cell2, y := read(c, 0, o)
		c.run(map[*Value]*Value{c.use(0, y): y, c.use(0, cell2): cell2})
		if cell2.Known {
			t.Errorf("a read after a call checks nothing")
		}
	})
	t.Run("an own read first", func(t *testing.T) {
		// The object's shape known from an own read, the holder's not: the
		// read checks.
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		c.prop(0, OpPropRead, Float64, o, shape1, 0)
		cell, _ := read(c, 0, o)
		c.run(nil)
		if cell.Known {
			t.Errorf("a holder read whose holder no read checked checks nothing")
		}
	})
	t.Run("a protected table", func(t *testing.T) {
		for _, tc := range []struct{ dep, table, call bool }{
			{true, true, false}, {true, false, false}, {false, true, false}, {true, true, true},
		} {
			c := newLoadsCase(t, 1)
			o := c.obj(0)
			c.prop(0, OpPropRead, Float64, o, shape1, 0)
			if tc.call {
				c.call(0, GoCall)
			}
			cell, _ := read(c, 0, o)
			if tc.dep {
				cell.IC.Holders.Holders[0].Cell = 0x9000
			}
			if tc.table {
				cell.IC.Holders.Table = 0xa000
			}
			want := tc.dep && tc.table && !tc.call
			c.want[cell] = want
			c.run(nil)
			if cell.Known != want {
				t.Errorf("%+v: Known = %v, want %v", tc, cell.Known, want)
			}
		}
	})
	t.Run("across a merge", func(t *testing.T) {
		// 0 -> 1, 2 -> 3: a call in one arm.
		c := newLoadsCase(t, 4, [2]int{0, 1}, [2]int{0, 2}, [2]int{1, 3}, [2]int{2, 3})
		o := c.obj(0)
		cell, x := read(c, 0, o)
		cellArm, yArm := read(c, 2, o)
		c.call(1, GoCall)
		cell3, y3 := read(c, 3, o)
		c.run(map[*Value]*Value{c.use(2, yArm): x, c.use(2, cellArm): cell, c.use(3, y3): y3, c.use(3, cell3): cell3})
	})
}

// A read of several shapes (Cases) makes its object known to be of one of
// them; a read of the same cases, in the same order, then finds the cell
// found before, each shape's case naming one, and its load the value read
// there, until something changes one of those shapes or writes a cell of
// a case.
func TestFactsCases(t *testing.T) {
	read := func(c loadsCase, i int, o *Value, cases ...PropertyCase) (*Value, *Value) {
		cell := c.prop(i, OpPropCell, Source, o, shape1, 2)
		cell.IC = &InlineCache{Cases: cases}
		return cell, c.f.newValue(c.blocks[i], OpLoadCell, Tagged, cell)
	}
	two := []PropertyCase{{Shape: shape2, Index: 3}}
	t.Run("found again", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		cell, x := read(c, 0, o, two...)
		cell2, y := read(c, 0, o, two...)
		c.run(map[*Value]*Value{c.use(0, y): x, c.use(0, cell2): cell})
		if c.f.FactCounts.Cases != 1 {
			t.Errorf("counts %+v, want one read of several shapes found again", c.f.FactCounts)
		}
	})
	t.Run("a case's cell written", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o, p := c.obj(0), c.obj(0)
		cell, _ := read(c, 0, o, two...)
		c.prop(0, OpPropWrite, None, p, shape2, 3, c.box(0, c.num(0)))
		cell2, y := read(c, 0, o, two...)
		c.run(map[*Value]*Value{c.use(0, y): y, c.use(0, cell2): cell})
	})
	t.Run("a cell of no case written", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o, p := c.obj(0), c.obj(0)
		_, x := read(c, 0, o, two...)
		c.prop(0, OpPropWrite, None, p, shape2, 4, c.box(0, c.num(0)))
		_, y := read(c, 0, o, two...)
		c.run(map[*Value]*Value{c.use(0, y): x})
	})
	t.Run("a transition from a case's shape", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o, p := c.obj(0), c.obj(0)
		read(c, 0, o, two...)
		c.add(0, p, shape2, shape3)
		cell2, y := read(c, 0, o, two...)
		c.run(map[*Value]*Value{c.use(0, y): y, c.use(0, cell2): cell2})
	})
	t.Run("other cases", func(t *testing.T) {
		c := newLoadsCase(t, 1)
		o := c.obj(0)
		read(c, 0, o, two...)
		cell2, y := read(c, 0, o, PropertyCase{Shape: shape2, Index: 4})
		c.run(map[*Value]*Value{c.use(0, y): y, c.use(0, cell2): cell2})
	})
	t.Run("a loop that writes a case's cell", func(t *testing.T) {
		// 0 -> 1 -> 2 -> 1, 1 -> 3.
		c := newLoadsCase(t, 4, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 1}, [2]int{1, 3})
		o, p := c.obj(0), c.obj(0)
		cell, _ := read(c, 0, o, two...)
		cell2, y := read(c, 2, o, two...)
		c.prop(2, OpPropWrite, None, p, shape1, 2, c.box(2, c.num(2)))
		c.run(map[*Value]*Value{c.use(2, y): y, c.use(2, cell2): cell})
	})
}

// A guard of an object's identity (OpSameObject) a dominating one of the
// same value made goes; one of another object, or of another value, stays.
func TestFactsSameObject(t *testing.T) {
	same := func(c loadsCase, i int, p *Value, at uint64, index int) *Value {
		v := c.f.newValue(c.blocks[i], OpSameObject, None, p)
		v.Const.Bits, v.Index = at, index
		return v
	}
	// 0 -> 1, 2 -> 3: a call in one arm, which changes no value's object.
	c := newLoadsCase(t, 4, [2]int{0, 1}, [2]int{0, 2}, [2]int{1, 3}, [2]int{2, 3})
	o, q := c.obj(0), c.obj(0)
	first := same(c, 0, o, 0x5000, 0)
	c.call(1, GoCall)
	again := same(c, 3, c.f.newValue(c.blocks[3], OpObjectOf, Ptr, o.Args[0]), 0x5000, 0)
	other := same(c, 3, o, 0x6000, 0)
	another := same(c, 3, q, 0x5000, 0)
	typed := same(c, 3, o, 0x5000, 1)
	c.run(nil)
	if first.Op != OpSameObject || again.Op != OpInvalid || other.Op != OpSameObject || another.Op != OpSameObject || typed.Op != OpSameObject {
		t.Errorf("ops %v %v %v %v %v, want the second guard of 0x5000 alone gone", first.Op, again.Op, other.Op, another.Op, typed.Op)
	}
}

// A method test in a polymorphic inline dispatch can identify the
// receiver, but only on the matching edge and while the lookup holds.
func TestFactsMethodEdge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		method      uint32
		call, known bool
	}{
		{"first", 11, false, true},
		{"second", 22, false, true},
		{"shared", 11, false, false},
		{"unprotected", 11, false, false},
		{"argument call", 11, true, false},
		{"transition", 11, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newFactsCase(t, 3, [2]int{0, 1}, [2]int{0, 2})
			b, obj := c.blocks[0], c.obj(0)
			cell := c.f.newValue(b, OpPropCell, Source, obj)
			cell.Const.Bits = shape1
			h := &HolderChain{Holders: [2]Holder{{Object: 1, Shape: 0x4000, Cell: 1}}, Table: 10, Method: 11}
			other := PropertyCase{Shape: shape2, Holders: [2]Holder{{Object: 2, Shape: 0x5000, Cell: 2}}, Table: 20, Method: 22}
			switch tc.name {
			case "shared":
				other.Method = h.Method
			case "unprotected":
				other.Method = 0
			}
			cell.IC = &InlineCache{Holders: h, Cases: []PropertyCase{other}}
			word := c.f.newValue(b, OpLoadCell, Tagged, cell)
			if tc.call {
				c.call(0, GoCall)
			}
			if tc.name == "transition" {
				c.add(0, c.obj(0), shape1, shape3)
			}
			b.Kind, b.Control = BlockIf, c.f.newValue(b, OpObjectIs, Bool, word)
			b.Control.Const.Bits = uint64(tc.method)
			shape := uint64(shape1)
			if tc.method == 22 {
				shape = shape2
			}
			c.read(1, obj, shape, tc.known)
			c.read(2, obj, shape, false)
			c.check()
		})
	}
}
