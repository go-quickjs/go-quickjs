package ssa

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

func newArrayEscapeFunc(t *testing.T, noElems bool) (*Func, *Block, *FrameState) {
	t.Helper()
	f := &Func{
		ThisSlot: -1,
		Keeps:    1,
		HomesEnd: 4,
		virtual:  []virtualRootEntry{{pool: 0x1000, root: virtualRoot{shape: 0x5000, proto: 0x2000, ok: true}}},
	}
	if noElems {
		f.ArrayProtos = [2]Holder{{Object: 0x2000, Shape: 0x3000}}
	}
	b := f.newBlock(0)
	b.Kind = BlockReturn
	f.Entries = []Entry{{Block: b}}
	st := f.newState(FrameState{PC: 0, n: 2})
	st.addUse()
	return f, b, st
}

func makeVirtualArray(f *Func, b *Block, st *FrameState, site CallSite, args ...*Value) (*Value, *Value, *Value) {
	call := f.newValue(b, OpCall, Tagged, args...)
	call.Index = 0
	call.State = st
	st.addUse()
	call.IC = &InlineCache{Calls: []*CallSite{&site}}
	cell := f.newValue(b, OpCallCell, Source, call)
	obj := f.newValue(b, OpKept, Tagged, cell, call)
	obj.Shadow = cell
	ptr := f.newValue(b, OpArrayOf, Ptr, obj)
	ptr.State = st
	st.addUse()
	return call, obj, ptr
}

func TestScalarReplaceArrayLiteralAndLength(t *testing.T) {
	t.Parallel()
	f, b, st := newArrayEscapeFunc(t, true)
	c1 := f.newValue(b, OpConst, Tagged)
	c1.Const = ir.Float(10)
	c2 := f.newValue(b, OpConst, Tagged)
	c2.Const = ir.Float(20)
	_, _, ptr := makeVirtualArray(f, b, st, CallSite{
		Pool: 0x1000, Alloc: true, Literal: true, Array: true, Argc: 2, ThisSlot: -1,
	}, c1, c2)
	k0 := f.newValue(b, OpConstF64, Float64)
	k0.Const = ir.Float(0)
	k1 := f.newValue(b, OpConstI32, Int32)
	k1.Const = ir.Value{Bits: 1}
	v99 := f.newValue(b, OpConstF64, Float64)
	v99.Const = ir.Float(99)
	w := f.newValue(b, OpElemWrite, None, ptr, k0, v99)
	w.State = st
	st.addUse()
	r0 := f.newValue(b, OpElemRead, Float64, ptr, k0)
	r0.State = st
	st.addUse()
	r1 := f.newValue(b, OpElemRead, Float64, ptr, k1)
	r1.State = st
	st.addUse()
	ln := f.newValue(b, OpLength, Float64, ptr.Args[0])
	ln.State = st
	st.addUse()
	sum1 := f.newValue(b, OpAddF64, Float64, r0, r1)
	sum2 := f.newValue(b, OpAddF64, Float64, sum1, ln)
	b.Control = f.newValue(b, OpBoxF64, Tagged, sum2)

	ok, _ := scalarReplace(f, dominators(f))
	if !ok || f.Virtuals != 1 {
		t.Fatalf("expected array literal virtualized: ok=%v Virtuals=%d\n%s", ok, f.Virtuals, f)
	}
	for _, blk := range f.Blocks {
		for _, v := range blk.Values {
			if v.Op == OpCall || v.Op == OpElemRead || v.Op == OpElemWrite || v.Op == OpLength {
				t.Fatalf("unexpected remaining op %v in:\n%s", v.Op, f)
			}
		}
	}
}

func TestScalarReplaceArraySharedLiteral(t *testing.T) {
	t.Parallel()
	f, b, st := newArrayEscapeFunc(t, true)
	call, _, ptr := makeVirtualArray(f, b, st, CallSite{
		Pool: 0x1000, Alloc: true, Literal: true, Shared: true, Array: true, Argc: 2, ThisSlot: -1,
	})
	f.SetSharedElems(call, []SharedElem{{Val: ir.Float(3)}, {Val: ir.Float(7)}})
	k1 := f.newValue(b, OpConstF64, Float64)
	k1.Const = ir.Float(1)
	r1 := f.newValue(b, OpElemRead, Float64, ptr, k1)
	r1.State = st
	st.addUse()
	b.Control = f.newValue(b, OpBoxF64, Tagged, r1)

	ok, _ := scalarReplace(f, dominators(f))
	if !ok || f.Virtuals != 1 {
		t.Fatalf("expected shared literal virtualized: ok=%v Virtuals=%d\n%s", ok, f.Virtuals, f)
	}
}

func TestScalarReplaceNewArrayHolesAndLimit(t *testing.T) {
	t.Parallel()
	// new Array(4) with intact NoElements protector reads hole as undefined.
	for _, intact := range []bool{true, false} {
		f, b, st := newArrayEscapeFunc(t, intact)
		ctor := f.newValue(b, OpConst, Tagged)
		ctor.Const = ir.Value{Kind: ir.Opaque, Bits: 0x4000}
		n4 := f.newValue(b, OpConst, Tagged)
		n4.Const = ir.Float(4)
		_, _, ptr := makeVirtualArray(f, b, st, CallSite{
			Callee: 0x4000, Pool: 0x1000, Alloc: true, Array: true, PoolRoom: 4, Argc: 1, ThisSlot: -1,
		}, ctor, n4)
		k1 := f.newValue(b, OpConstF64, Float64)
		k1.Const = ir.Float(1)
		cell := f.newValue(b, OpElemCell, Source, ptr, k1)
		cell.State = st
		st.addUse()
		ld := f.newValue(b, OpLoadCell, Tagged, cell)
		b.Control = ld

		ok, _ := scalarReplace(f, dominators(f))
		if intact {
			if !ok || f.Virtuals != 1 || !f.NoElements {
				t.Fatalf("intact protector: want ok=true Virtuals=1 NoElements=true, got ok=%v Virtuals=%d NoElements=%v", ok, f.Virtuals, f.NoElements)
			}
		} else {
			if ok || f.Virtuals != 0 {
				t.Fatalf("broken protector: want escape (ok=false Virtuals=0), got ok=%v Virtuals=%d", ok, f.Virtuals)
			}
		}
	}

	// new Array(17) exceeds maxVirtualArrayLen (16) and must not be virtualized.
	f, b, st := newArrayEscapeFunc(t, true)
	ctor := f.newValue(b, OpConst, Tagged)
	ctor.Const = ir.Value{Kind: ir.Opaque, Bits: 0x4000}
	n17 := f.newValue(b, OpConst, Tagged)
	n17.Const = ir.Float(17)
	_, _, ptr := makeVirtualArray(f, b, st, CallSite{
		Callee: 0x4000, Pool: 0x1000, Alloc: true, Array: true, PoolRoom: 17, Argc: 1, ThisSlot: -1,
	}, ctor, n17)
	k0 := f.newValue(b, OpConstF64, Float64)
	k0.Const = ir.Float(0)
	v1 := f.newValue(b, OpConstF64, Float64)
	v1.Const = ir.Float(1)
	w := f.newValue(b, OpElemWrite, None, ptr, k0, v1)
	w.State = st
	st.addUse()
	r := f.newValue(b, OpElemRead, Float64, ptr, k0)
	r.State = st
	st.addUse()
	b.Control = f.newValue(b, OpBoxF64, Tagged, r)
	if ok, _ := scalarReplace(f, dominators(f)); ok || f.Virtuals != 0 {
		t.Fatalf("new Array(17) should escape: ok=%v Virtuals=%d", ok, f.Virtuals)
	}
}

func TestScalarReplaceArrayDynIndex(t *testing.T) {
	t.Parallel()
	// Both Float64 and Int32 dynamic keys on a 2-element virtual array must
	// virtualize and emit the matching comparison op (OpCmpF64 vs OpCmpI32).
	for _, keyType := range []Type{Float64, Int32} {
		f, b, st := newArrayEscapeFunc(t, true)
		c0 := f.newValue(b, OpConst, Tagged)
		c0.Const = ir.Float(11)
		c1 := f.newValue(b, OpConst, Tagged)
		c1.Const = ir.Float(22)
		_, _, ptr := makeVirtualArray(f, b, st, CallSite{
			Pool: 0x1000, Alloc: true, Literal: true, Array: true, Argc: 2, ThisSlot: -1,
		}, c0, c1)
		slot := f.newValue(b, OpLoadSlot, Tagged)
		var key *Value
		if keyType == Int32 {
			u := f.newValue(b, OpUnboxF64, Float64, slot)
			u.State = st
			st.addUse()
			key = f.newValue(b, OpToInt32, Int32, u)
		} else {
			key = f.newValue(b, OpUnboxF64, Float64, slot)
			key.State = st
			st.addUse()
		}
		rd := f.newValue(b, OpElemRead, Float64, ptr, key)
		rd.State = st
		st.addUse()
		b.Control = f.newValue(b, OpBoxF64, Tagged, rd)

		ok, _ := scalarReplace(f, dominators(f))
		if !ok || f.Virtuals != 1 {
			t.Fatalf("keyType=%v: expected virtualized, got ok=%v Virtuals=%d\n%s", keyType, ok, f.Virtuals, f)
		}
		wantCmp := OpCmpF64
		if keyType == Int32 {
			wantCmp = OpCmpI32
		}
		foundCmp := 0
		for _, blk := range f.Blocks {
			for _, v := range blk.Values {
				if v.Op == wantCmp {
					if v.Args[0].Type != keyType || v.Args[1].Type != keyType {
						t.Fatalf("keyType=%v: mismatched cmp operand types %v, %v", keyType, v.Args[0].Type, v.Args[1].Type)
					}
					foundCmp++
				} else if v.Op == OpCmpF64 || v.Op == OpCmpI32 {
					t.Fatalf("keyType=%v: unexpected cmp op %v", keyType, v.Op)
				}
			}
		}
		if foundCmp != 2 {
			t.Fatalf("keyType=%v: want 2 %v ops, got %d\n%s", keyType, wantCmp, foundCmp, f)
		}
	}

	// Dynamic load on a 3-element array must escape.
	f, b, st := newArrayEscapeFunc(t, true)
	c := f.newValue(b, OpConst, Tagged)
	c.Const = ir.Float(1)
	_, _, ptr := makeVirtualArray(f, b, st, CallSite{
		Pool: 0x1000, Alloc: true, Literal: true, Array: true, Argc: 3, ThisSlot: -1,
	}, c, c, c)
	slot := f.newValue(b, OpLoadSlot, Tagged)
	key := f.newValue(b, OpUnboxF64, Float64, slot)
	key.State = st
	st.addUse()
	rd := f.newValue(b, OpElemRead, Float64, ptr, key)
	rd.State = st
	st.addUse()
	b.Control = f.newValue(b, OpBoxF64, Tagged, rd)
	if ok, _ := scalarReplace(f, dominators(f)); ok || f.Virtuals != 0 {
		t.Fatalf("3-element dynamic load should escape: ok=%v Virtuals=%d", ok, f.Virtuals)
	}
}

func TestScalarReplaceArrayPushEscapes(t *testing.T) {
	t.Parallel()
	f, b, st := newArrayEscapeFunc(t, true)
	_, obj, _ := makeVirtualArray(f, b, st, CallSite{
		Pool: 0x1000, Alloc: true, Literal: true, Array: true, Argc: 0, ThisSlot: -1,
	})
	val := f.newValue(b, OpConst, Tagged)
	val.Const = ir.Float(5)
	push := f.newValue(b, OpCall, Tagged, obj, val)
	push.Index = 1
	push.State = st
	st.addUse()
	push.IC = &InlineCache{Calls: []*CallSite{{Push: true, Argc: 1, ThisSlot: -1}}}
	b.Control = push
	if ok, _ := scalarReplace(f, dominators(f)); ok || f.Virtuals != 0 {
		t.Fatalf("pushed array should escape: ok=%v Virtuals=%d", ok, f.Virtuals)
	}
}

// A dynamic-index read of a two-element array in a block a generator's
// yield ends (Block's Yield) splits the block at the read (splitDynElem):
// the yield, and the register its value is in (YieldSlot), go with the
// block's end. The split had left the yield at register 0, which mir's
// yield exit would have handed to the generator's caller.
func TestScalarReplaceArrayDynIndexKeepsYield(t *testing.T) {
	t.Parallel()
	f, b, st := newArrayEscapeFunc(t, true)
	c0 := f.newValue(b, OpConst, Tagged)
	c0.Const = ir.Float(11)
	c1 := f.newValue(b, OpConst, Tagged)
	c1.Const = ir.Float(22)
	_, _, ptr := makeVirtualArray(f, b, st, CallSite{
		Pool: 0x1000, Alloc: true, Literal: true, Array: true, Argc: 2, ThisSlot: -1,
	}, c0, c1)
	slot := f.newValue(b, OpLoadSlot, Tagged)
	key := f.newValue(b, OpUnboxF64, Float64, slot)
	key.State = st
	st.addUse()
	rd := f.newValue(b, OpElemRead, Float64, ptr, key)
	rd.State = st
	st.addUse()
	f.newValue(b, OpBoxF64, Tagged, rd)
	ys := f.newState(FrameState{PC: 1, n: 2})
	ys.addUse()
	b.Kind, b.State, b.Yield, b.YieldSlot = BlockExit, ys, true, 1
	if ok, _ := scalarReplace(f, dominators(f)); !ok || f.Virtuals != 1 {
		t.Fatalf("not virtualized: ok=%v Virtuals=%d\n%s", ok, f.Virtuals, f)
	}
	yields := 0
	for _, blk := range f.Blocks {
		if blk.Yield {
			yields++
			if blk.YieldSlot != 1 || blk.Kind != BlockExit || blk.State != ys {
				t.Errorf("b%d: yield of register %d, kind %v, state %p; want register 1, an exit at the yield's state\n%s", blk.ID, blk.YieldSlot, blk.Kind, blk.State, f)
			}
		}
	}
	if yields != 1 {
		t.Errorf("%d blocks yield, want 1\n%s", yields, f)
	}
}
