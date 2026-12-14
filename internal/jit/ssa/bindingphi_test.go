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
