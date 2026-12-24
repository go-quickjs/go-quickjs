package ssa

import "testing"

func TestCarryBindingNumber(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"", "call before read", "call after store", "other binding", "other closure", "another entry", "unknown value on one edge"} {
		t.Run(boundary, func(t *testing.T) {
			t.Parallel()
			c := newFactsCase(t, 4, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 3}, [2]int{3, 1})
			f := c.f
			h, body, back := c.blocks[1], c.blocks[2], c.blocks[3]
			cell := func(b *Block) *Value {
				v := f.newValue(b, OpUpvalueCell, Source)
				v.Aux, v.Index, v.Const.Bits = 2, 3, 99
				return v
			}
			store := func(b *Block) (*Value, *Value) {
				n := f.newValue(b, OpConstF64, Float64)
				write := f.newValue(b, OpPropWrite, None, cell(b), f.newValue(b, OpBoxF64, Tagged, n))
				write.Upvalue = true
				return n, write
			}
			initial, _ := store(c.blocks[0])
			f.newValue(c.blocks[0], OpPoll, None)
			if boundary == "call before read" {
				c.call(2, GoHost)
			}
			read := f.newValue(body, OpLoadCell, Tagged, cell(body))
			guard := f.newValue(body, OpUnboxF64, Float64, read)
			next, write := store(back)
			switch boundary {
			case "call after store":
				c.call(3, GoHost)
			case "other binding":
				write.Args[0].Index++
			case "other closure":
				write.Args[0].Const.Bits++
			case "another entry":
				f.Entries = append(f.Entries, Entry{Block: body})
			case "unknown value on one edge":
				write.Args[1].Op, write.Args[1].Args = OpLoadSlot, nil
			}
			dom := dominators(f)
			var loops loopForest
			loops.build(f, dom)
			got := carryBindingNumbers(f, dom, &loops)
			if got != (boundary == "") {
				t.Fatalf("carried = %t", got)
			}
			if got && (h.Values[0] != guard || guard.Op != OpPhi || guard.Block != h || guard.Args[0] != initial || guard.Args[1] != next) {
				t.Fatalf("loop phi %v has operands %v", guard, guard.Args)
			}
			if !got && (guard.Op != OpUnboxF64 || guard.Block != body) {
				t.Fatal("lost the original guard")
			}
			if write.Op != OpPropWrite {
				t.Fatal("lost the captured store")
			}
		})
	}
}

// TestBindingPhis is a merge of two reads of one cell, with what each arm
// does after its read: which phi rematerializeUpvalues reads again, the
// binding's own, and what checkBindingPhis finds wrong with its mark.
func TestBindingPhis(t *testing.T) {
	t.Parallel()
	const index = 3
	// arm is one of the two, whose read of the cell is read.
	type arm struct {
		*factsCase
		i    int
		read *Value
	}
	cell := func(a arm, index, aux int) *Value {
		v := a.f.newValue(a.blocks[a.i], OpUpvalueCell, Source)
		v.Index, v.Aux = index, aux
		return v
	}
	write := func(a arm, index, aux int, x *Value) {
		if x == nil {
			x = a.f.newValue(a.blocks[a.i], OpConst, Tagged)
		}
		a.f.newValue(a.blocks[a.i], OpPropWrite, None, cell(a, index, aux), x).Upvalue = true
	}
	for _, c := range []struct {
		name string
		// aux is the cells' Aux, binding the phi's mark, after what each
		// arm does after its read.
		aux     int
		binding int32
		after   func(a arm)
		// again is whether the cell is read again at the merge, bad
		// whether the mark is wrong.
		again, bad bool
	}{
		{name: "the binding", binding: 2*index + 1, again: true},
		{name: "a copy, then a call", after: func(a arm) { a.call(a.i, GoCall) }},
		{name: "another binding given it", binding: 2*index + 3, bad: true},
		{name: "a call", binding: 2*index + 1, bad: true, after: func(a arm) { a.call(a.i, GoCall) }},
		{name: "a leaf and a scope's end", binding: 2*index + 1, again: true, after: func(a arm) {
			a.call(a.i, GoLeaf)
			a.call(a.i, GoClose)
		}},
		{name: "written", binding: 2*index + 1, bad: true, after: func(a arm) { write(a, index, 0, nil) }},
		{name: "written back after a call", binding: 2*index + 1, again: true, after: func(a arm) {
			a.call(a.i, GoCall)
			write(a, index, 0, a.read)
		}},
		{name: "another written", binding: 2*index + 1, again: true, after: func(a arm) { write(a, index+1, 0, nil) }},
		{name: "an inlined callee's written", binding: 2*index + 1, bad: true, after: func(a arm) { write(a, 0, 2, nil) }},
		{name: "a local no closure assigns, a call", aux: 1, binding: 2*index + 2, again: true, after: func(a arm) { a.call(a.i, GoCall) }},
		{name: "a local a closure assigns, a call", aux: 1, binding: 2*index + 2, bad: true, after: func(a arm) {
			a.f.assignedCells = []bool{index: true}
			a.call(a.i, GoCall)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fc := newFactsCase(t, 4, [2]int{0, 1}, [2]int{0, 2}, [2]int{1, 3}, [2]int{2, 3})
			f := fc.f
			var reads [2]*Value
			for i := range reads {
				a := arm{factsCase: fc, i: 1 + i}
				a.read = f.newValue(fc.blocks[a.i], OpLoadCell, Tagged, cell(a, index, c.aux))
				if reads[i] = a.read; c.after != nil {
					c.after(a)
				}
			}
			phi := f.newValue(fc.blocks[3], OpPhi, Tagged, reads[0], reads[1])
			phi.Binding = c.binding
			if err := checkBindingPhis(f, nil); (err != nil) != c.bad {
				t.Errorf("checkBindingPhis: %v, want an error: %t", err, c.bad)
			}
			if c.bad {
				return
			}
			rematerializeUpvalues(f)
			if again := phi.Op == OpLoadCell; again != c.again {
				t.Fatalf("read again: %t, want %t", again, c.again)
			}
			if x := phi.Args[0]; c.again && (phi.Block != fc.blocks[3] || x.Op != OpUpvalueCell || x.Index != index || x.Aux != c.aux) {
				t.Errorf("reads %v (index %d, aux %d)", x.Op, x.Index, x.Aux)
			}
		})
	}
}
