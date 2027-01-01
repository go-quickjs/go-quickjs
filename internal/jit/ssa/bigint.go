package ssa

import "github.com/go-quickjs/go-quickjs/internal/jit/ir"

// BigInts of 64 bits, made natively, as V8's code makes its BigInt64
// values: an operator of BigInts held in their values, unboxed, Int64s
// (OpBigUnbox) or, past the int64 range, Uint64s from 0 to 2^64-1
// (OpBigUnboxU64), which a 64-bit hash or generator holds; and
// BigInt.asUintN(64, ...) and asIntN's of operators made on their operands'
// low 64 bits alone (wraps), as V8 truncates them to machine words.

// BigIntFeedback is Feedback that knows an arithmetic or relational
// operator at a PC met BigInts held in their values, as V8's feedback
// names BigInt64 operands: the code makes it on them unboxed, natively,
// until a speculation fails -- an operand of another type, or a result
// outside the range -- and the site is generic. BigInt is a site's that
// met BigInts at all; BigIntWide one's that met some from 2^63 to 2^64-1,
// and none below -2^63, which the code makes as Uint64s; BigIntFailed
// one's whose speculation failed in code compiled before (Feedback's
// Generic, but for what the interpreter saw of BigInts on the heap).
type BigIntFeedback interface {
	BigInt(pc int) bool
	BigIntWide(pc int) bool
	BigIntFailed(pc int) bool
}

// BigInt constants' kinds (BigIntConstFeedback): one on the heap, one in
// the int64 range, and one from 2^63 to 2^64-1, held in its value past
// the int64 range.
const (
	BigConstHeap = iota
	BigConstInt64
	BigConstUint64
)

// PureBodyFeedback is Feedback that knows its function is a pure body the
// call path evaluates without its register code (the VM's pureCall), so
// that none of its sites has the interpreter's marks or can have them. A
// pure body the VM gives its register code is none: its sites are marked
// as any function's are.
type PureBodyFeedback interface {
	PureBody() bool
}

// pureBody reports whether the frame being built is a pure body's
// (PureBodyFeedback).
func (b *builder) pureBody() bool {
	f, ok := b.fb.(PureBodyFeedback)
	return ok && f.PureBody()
}

// bigFeedback is the builder's BigIntFeedback, or nil.
func (b *builder) bigFeedback() BigIntFeedback {
	fb, _ := b.fb.(BigIntFeedback)
	return fb
}

// bigConst is the bits and kind of v, a BigInt constant's load from its
// cell (ir.BigIntConst), if it is one held in its value.
func bigConst(v *Value) (uint64, int, bool) {
	if v.Op == OpLoadCell && (v.Aux == BigConstInt64 || v.Aux == BigConstUint64) && v.Args[0].Op == OpConstCell {
		return v.Const.Bits, v.Aux, true
	}
	return 0, 0, false
}

// boxedBig is the unboxed BigInt v boxes (OpBigBox), or nil.
func boxedBig(v *Value) *Value {
	if v.Op == OpKept && v.Args[1].Op == OpBigBox {
		return v.Args[1].Args[0]
	}
	return nil
}

// bigOperator reports whether op is one native code makes of two unboxed
// BigInts (bigNative), and whether it makes a BigInt, which needs a keep
// cell for its box.
func bigOperator(op ir.Operator) (native, arith bool) {
	switch op {
	case ir.Add, ir.Sub, ir.Mul, ir.Div, ir.Mod, ir.Pow, ir.BitAnd, ir.BitOr, ir.BitXor, ir.Shl, ir.Shr:
		return true, true
	case ir.Lt, ir.Le, ir.Gt, ir.Ge:
		return true, false
	}
	return false, false
}

// bigType is the type an operator of x and y, BigInts, is made in
// (bigNative): Int64, Uint64, or None where neither holds both -- a
// negative constant with one past the int64 range. An operand already
// unboxed (a box's) or a constant says what it is, but for the site's
// feedback: Uint64 where it met BigInts past the int64 range, operands or
// result (BigIntWide) -- a sum of Int64s that grows past 2^63 -- unless a
// constant is negative, and Int64 otherwise. An unboxed operand of the
// other type is checked to be in both ranges (OpBigSign).
func bigType(wide bool, xs ...*Value) Type {
	unsigned, signed, negative, past := false, false, false, false
	for _, x := range xs {
		if u := boxedBig(x); u != nil {
			unsigned, signed = unsigned || u.Type == Uint64, signed || u.Type == Int64
			continue
		}
		if bits, kind, ok := bigConst(x); ok {
			switch {
			case kind == BigConstUint64:
				past = true
			case int64(bits) < 0:
				negative = true
			}
		}
	}
	switch {
	case past && negative:
		return None
	case past:
		return Uint64
	case negative:
		return Int64
	case wide, unsigned && !signed:
		return Uint64
	}
	return Int64
}

// bigAs is x, a BigInt, unboxed as t: a box's value, checked to be in
// t's range where it is of the other type; a constant's bits; or any
// other value's guarded unboxing, which exits as kind says.
func (b *builder) bigAs(blk *Block, x *Value, t Type, gd *guarder) *Value {
	if u := boxedBig(x); u != nil {
		if u.Type == t {
			return u
		}
		return gd.guard(OpBigSign, t, ir.GuardExit, u)
	}
	if t == Uint64 {
		return gd.guard(OpBigUnboxU64, Uint64, ir.GuardExit, x)
	}
	return gd.guard(OpBigUnbox, Int64, ir.GuardExit, x)
}

// bigBoxed is x, an unboxed BigInt, as a value: boxed in a keep cell of
// its own (OpBigBox), as a call's result is kept.
func (b *builder) bigBoxed(blk *Block, x *Value) *Value {
	return b.kept(blk, b.f.newValue(blk, OpBigBox, Tagged, x))
}

// kept is box, a value made in a keep cell of its own (boxes), given one
// and read from it.
func (b *builder) kept(blk *Block, box *Value) *Value {
	f := b.f
	box.Index = f.Keeps
	f.Keeps++
	cell := f.newValue(blk, OpBigCell, Source, box)
	v := f.newValue(blk, OpKept, Tagged, cell, box)
	v.Shadow = cell
	return v
}

// bigCount is the count of a BigInt shift whose right operand is y, a
// constant from 0 to 63, or -1.
func bigCount(y *Value) int {
	if bits, kind, ok := bigConst(y); ok && kind == BigConstInt64 && bits < 64 {
		return int(bits)
	}
	return -1
}

// bigNative is in, an operator at pc of the frame being built -- the
// root's, or a callee's inlined, whose own feedback the builder asks --
// made on BigInts unboxed where the site met BigInts held in their values
// (BigIntFeedback), or, in a pure body, an operand is one unboxed
// already, and its
// speculation has not failed: an arithmetic or bitwise operator's result
// boxed, which exits where it is outside its type's range, a shift by a
// constant from 0 to 63, a division by none but zero; or a comparison's
// boolean. It is nil for any other, which goArith makes, or the number's.
func (b *builder) bigNative(blk *Block, pc int, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) *Value {
	op := in.Operator
	native, _ := bigOperator(op)
	fb := b.bigFeedback()
	if !native || fb == nil || b.generic(pc) ||
		in.Left.Slot < 0 || in.Right.Slot < 0 {
		return nil
	}
	f := b.f
	x, y := operand(in.Left), operand(in.Right)
	if !fb.BigInt(pc) && !(b.pureBody() && (boxedBig(x) != nil || boxedBig(y) != nil)) {
		// No BigInt met. In a pure body, whose sites the interpreter never
		// runs and never marks (the VM's pureCall) -- a callback such as
		// (x) => x <= last -- an operand native code has unboxed already,
		// a BigInt typed array's element (OpBigElemRead), is a BigInt
		// whatever the site met, as V8's code types its BigInt64 values.
		// Anywhere else the site learns at its exits, first that it met
		// BigInts and then, once its int64's form overflows, BigInts from
		// 0 to 2^64-1 (the VM's jitRegBigIntSeen): made as an int64's before
		// either, a sum of squares past 2^63 had met an entry's
		// speculation of an Int64 first, under QJS_JIT_STRESS, and its
		// phis had been left generic.
		return nil
	}
	count := 0
	if op == ir.Shl || op == ir.Shr {
		if count = bigCount(y); count < 0 {
			return nil
		}
	}
	var t Type
	if op == ir.Shl || op == ir.Shr {
		t = bigType(fb.BigIntWide(pc), x)
	} else {
		// A power has no Uint64 form: its operands are Int64s, or it
		// exits.
		t = bigType(fb.BigIntWide(pc) && op != ir.Pow, x, y)
	}
	if t == None || op == ir.Pow && t != Int64 {
		return nil
	}
	xi := b.bigAs(blk, x, t, gd)
	if op == ir.Shl || op == ir.Shr {
		var r *Value
		switch {
		case op == ir.Shr && t == Uint64:
			r = f.newValue(blk, OpShrW, t, xi)
		case op == ir.Shr:
			r = f.newValue(blk, OpSarW, t, xi)
		case t == Uint64:
			r = gd.guard(OpShlU64, t, ir.GuardExit, xi)
		default:
			r = gd.guard(OpShlI64, t, ir.GuardExit, xi)
		}
		r.Index = count
		return b.bigBoxed(blk, r)
	}
	yi := b.bigAs(blk, y, t, gd)
	var r *Value
	signed := t == Int64
	switch op {
	case ir.Add:
		r = gd.guard(pick(signed, OpAddI64, OpAddU64), t, ir.GuardExit, xi, yi)
	case ir.Sub:
		r = gd.guard(pick(signed, OpSubI64, OpSubU64), t, ir.GuardExit, xi, yi)
	case ir.Mul:
		r = gd.guard(pick(signed, OpMulI64, OpMulU64), t, ir.GuardExit, xi, yi)
	case ir.Div:
		r = gd.guard(pick(signed, OpDivI64, OpDivU64), t, ir.GuardExit, xi, yi)
	case ir.Mod:
		r = gd.guard(pick(signed, OpModI64, OpModU64), t, ir.GuardExit, xi, yi)
	case ir.Pow:
		r = gd.guard(OpPowI64, t, ir.GuardExit, xi, yi)
	case ir.BitAnd:
		r = f.newValue(blk, OpAndW, t, xi, yi)
	case ir.BitOr:
		r = f.newValue(blk, OpOrW, t, xi, yi)
	case ir.BitXor:
		r = f.newValue(blk, OpXorW, t, xi, yi)
	default:
		c := f.newValue(blk, OpCmpI64, Bool, xi, yi)
		c.Aux = int(op)
		return c
	}
	return b.bigBoxed(blk, r)
}

// bigUnary is in, a negation or a bitwise not at pc of the frame being
// built, the root's or an inlined callee's, made on a
// BigInt unboxed as an Int64 where the site met BigInts held in their
// values (BigIntFeedback) and its speculation has not failed: -x exits for
// the most negative int64, ~x nowhere; or, of a postfix step's conversion
// (ToNumeric), the BigInt as it is; or nil. A unary + of one throws, and is
// marked nowhere.
func (b *builder) bigUnary(blk *Block, pc int, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) *Value {
	fb := b.bigFeedback()
	if in.Operator != ir.Neg && in.Operator != ir.BitNot && in.Operator != ir.Pos || fb == nil || b.generic(pc) || !fb.BigInt(pc) ||
		in.Left.Slot < 0 {
		return nil
	}
	f := b.f
	if in.Operator == ir.Pos {
		x := operand(in.Left)
		b.bigAs(blk, x, bigType(fb.BigIntWide(pc), x), gd)
		return x
	}
	x := b.bigAs(blk, operand(in.Left), Int64, gd)
	c := f.newValue(blk, OpConstI64, Int64)
	var r *Value
	if in.Operator == ir.Neg {
		r = gd.guard(OpSubI64, Int64, ir.GuardExit, c, x)
	} else {
		c.Const = ir.Value{Bits: ^uint64(0)}
		r = f.newValue(blk, OpXorW, Int64, x, c)
	}
	return b.bigBoxed(blk, r)
}

// bigStep is in, a step, ++ or --, at pc of the frame being built, the
// root's or an inlined callee's, made on a BigInt unboxed, 1 added or taken
// away, where the site met BigInts held in their values (BigIntFeedback) and
// its speculation has not failed: as bigNative's x + 1n and x - 1n, it exits
// past its type's range; or nil.
func (b *builder) bigStep(blk *Block, pc int, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) *Value {
	fb := b.bigFeedback()
	if fb == nil || b.generic(pc) || !fb.BigInt(pc) || in.Left.Slot < 0 {
		return nil
	}
	f := b.f
	x := operand(in.Left)
	t := bigType(fb.BigIntWide(pc), x)
	xi := b.bigAs(blk, x, t, gd)
	one := f.newValue(blk, OpConstI64, t)
	one.Const = ir.Value{Bits: 1}
	signed := t == Int64
	op := pick(signed, OpAddI64, OpAddU64)
	if in.Operator == ir.Sub {
		op = pick(signed, OpSubI64, OpSubU64)
	}
	return b.bigBoxed(blk, gd.guard(op, t, ir.GuardExit, xi, one))
}

// bigElse ends blk with a branch on whether x, the operand of the step or of
// the conversion at pc, is a BigInt, where the site met BigInts and is generic:
// one on the heap, or numbers too. It returns the block for a BigInt, and the
// one for anything else, which the instruction goes on in; or nil. A step of a
// BigInt on the heap had left native code at each turn, and its loop was the
// interpreter's.
func (b *builder) bigElse(blk *Block, pc int, x *Value, gd *guarder) (big, other *Block) {
	fb := b.bigFeedback()
	if fb == nil || !b.generic(pc) || !fb.BigInt(pc) || !b.goCalls() || x.Op == OpConst {
		return nil, nil
	}
	is := gd.guard(OpTypeIs, Bool, ir.HostExit, x)
	is.Index = int(ir.TypeBigInt)
	big, other, _ = b.split(blk, is, true)
	return big, other
}

// bigStepGo is the step in, ++ or --, of x, a BigInt, by a call of Go from
// native code (GoArith), as goArith makes x + 1n.
func (b *builder) bigStepGo(blk *Block, in ir.Instruction, x *Value, gd *guarder) *Value {
	f := b.f
	one := f.newValue(blk, OpConstI64, Int64)
	one.Const = ir.Value{Bits: 1}
	call := gd.guard(OpCall, Tagged, ir.HostExit, x, b.bigBoxed(blk, one))
	f.cache(call).Calls, call.Index = f.oneSite(CallSite{Go: GoArith, Argc: int(in.Operator), ThisSlot: -1, Big: true}), f.Keeps
	f.Keeps++
	cell := f.newValue(blk, OpCallCell, Source, call)
	r := f.newValue(blk, OpKept, Tagged, cell, call)
	r.Shadow = cell
	return r
}

// relationalBig is bigNative's comparison, for a branch on one, or nil.
func (b *builder) relationalBig(blk *Block, pc int, in ir.Instruction, operand func(ir.Operand) *Value, gd *guarder) *Value {
	if !relational(in.Operator) {
		return nil
	}
	return b.bigNative(blk, pc, in, operand, gd)
}

// pick is a if signed, b if not.
func pick(signed bool, a, b Op) Op {
	if signed {
		return a
	}
	return b
}

// wrapOperator reports whether op's result's low 64 bits are those of its
// operands' low 64 bits under it: the sum, the difference, the product,
// the bitwise operators, and a left shift by a constant below 64.
func wrapOperator(op ir.Operator) bool {
	switch op {
	case ir.Add, ir.Sub, ir.Mul, ir.BitAnd, ir.BitOr, ir.BitXor, ir.Shl:
		return true
	}
	return false
}

// wraps reports whether the operator at pc of the root is made on its
// operands' low 64 bits, a word, as V8 truncates BigInt.asUintN(64, x op y)
// to machine words: one wrapOperator names, whose result only such an
// operator or BigInt.asUintN or asIntN of 64 bits or fewer takes (asN),
// before which nothing runs but reads of locals and constants and other
// such operators -- what nothing has changed by, so that their guards and
// the call's exit to the state before the first of them, and Go makes
// them over again; no state has the operator's result, which is no value.
// Nor is any speculation of theirs one that failed (BigIntFailed).
func (b *builder) wraps(pc int) bool {
	if b.cur != b.root {
		return false
	}
	if b.wrapped == nil {
		b.wrapped = b.f.bytes(len(b.p.Code))
	}
	switch b.wrapped[pc] {
	case 1:
		return true
	case 2:
		return false
	}
	// What it takes is after it: no cycle comes back here.
	b.wrapped[pc] = 2
	if b.wrapsAt(pc) {
		b.wrapped[pc] = 1
		return true
	}
	return false
}

func (b *builder) wrapsAt(pc int) bool {
	p := b.p
	in := p.Code[pc]
	fb := b.bigFeedback()
	if fb == nil || in.Op != ir.Binary || !wrapOperator(in.Operator) || in.Left.Slot < 0 || in.Right.Slot < 0 ||
		!reachable(p, pc) || pc+1 >= len(p.Code) || fb.BigIntFailed(pc) {
		return false
	}
	if in.Operator == ir.Shl && b.wrapCount(pc, in.Right.Slot) < 0 {
		return false
	}
	d := in.Dest
	// Register code's operator writes a register -- one no closure
	// captures -- that what takes it is the last to read (below); a slot
	// program's, its stack's top, which an instruction after it writes
	// only above.
	reg := p.Origin != nil
	if reg && (d < 0 || d >= p.Regs || p.IsCaptured(d)) || !reg && d != p.Locals+p.Maps[pc+1].Depth-1 {
		return false
	}
	over := func(dest int) bool {
		if reg {
			return dest == d
		}
		return dest <= d
	}
	for k := pc + 1; k < len(p.Code); k++ {
		if !reachable(p, k) || b.blockAt[k] != nil {
			return false
		}
		c := p.Code[k]
		if b.wrapReads(k, d) {
			if reg && c.Dest != d && p.LiveAt(k+1, d) {
				// Read after what takes it, which a word is not.
				return false
			}
			return b.wrapTakes(k, d)
		}
		switch c.Op {
		case ir.Nop:
		case ir.Copy:
			if c.Check || over(c.Dest) || !b.wrapLocal(c.Left) {
				return false
			}
		case ir.CopyPair:
			if over(c.Dest) || reg && c.Dest+1 == d || !b.wrapLocal(c.Left) || !b.wrapLocal(c.Right) {
				return false
			}
		case ir.BigIntConst:
			cf, ok := b.fb.(BigIntConstFeedback)
			if !ok || over(c.Dest) {
				return false
			}
			if cell, _, _, ok := cf.BigIntCell(k); !ok || cell == 0 {
				return false
			}
		case ir.Binary:
			if over(c.Dest) || !b.wraps(k) {
				return false
			}
		default:
			return false
		}
	}
	return false
}

// wrapLocal reports whether o is a literal or a local's read that makes
// nothing and can exit nowhere: not a captured binding's, nor a captured
// local's.
func (b *builder) wrapLocal(o ir.Operand) bool {
	p := b.p
	return o.Slot < 0 || o.Slot < p.Locals && !p.IsCaptured(o.Slot) && !(o.Slot >= p.UpvalueBase && o.Slot < p.UpvalueBase+p.Upvalues)
}

// wrapReads reports whether the instruction at k reads slot d, a value a
// wrapped operator made: an operand of an operator, or of a call.
func (b *builder) wrapReads(k, d int) bool {
	c := b.p.Code[k]
	switch {
	case c.Op == ir.Host && c.Window:
		// Register code's call: its window's registers.
		return d >= c.Left.Slot && d < c.Left.Slot+2+c.Extra
	case c.Op == ir.Host, c.Op == ir.Call:
		return d >= b.p.Locals && d < b.p.Locals+b.p.Maps[k].Depth
	}
	return c.Left.Slot == d || c.Right.Slot == d || c.Third.Slot == d
}

// wrapTakes reports whether the instruction at k, which reads slot d, a
// value a wrapped operator made, takes only its low 64 bits: a wrapped
// operator's operand -- not a shift's count -- or the last argument of a
// call of BigInt.asUintN or asIntN (asN).
func (b *builder) wrapTakes(k, d int) bool {
	c := b.p.Code[k]
	switch c.Op {
	case ir.Binary:
		if c.Operator == ir.Shl && c.Right.Slot == d || c.Left.Slot == c.Right.Slot {
			return false
		}
		return b.wraps(k)
	case ir.Host:
		_, ok := b.asN(k)
		last := b.p.Locals + b.p.Maps[k].Depth - 1
		if c.Window {
			// The window's last argument.
			last = c.Left.Slot + 1 + c.Extra
		}
		return ok && d == last
	}
	return false
}

// wrapCount is the count of the shift at pc whose right operand is slot s,
// the constant the instruction before it pushes, from 0 to 63, or -1: one
// it alone comes after, not a join's -- x << (c ? 70n : 1n).
func (b *builder) wrapCount(pc, s int) int {
	p := b.p
	if pc == 0 || b.blockAt[pc] != nil || p.Code[pc-1].Op != ir.BigIntConst || p.Code[pc-1].Dest != s {
		return -1
	}
	cf, ok := b.fb.(BigIntConstFeedback)
	if !ok {
		return -1
	}
	if _, bits, kind, ok := cf.BigIntCell(pc - 1); ok && kind == BigConstInt64 && bits < 64 {
		return int(bits)
	}
	return -1
}

// asN is the intrinsic of the call at pc if it is BigInt.asUintN's or
// asIntN's (OpZextW, OpSextW), whose width Fn is.
func (b *builder) asN(pc int) (Intrinsic, bool) {
	k, ok := b.intrinsic(pc)
	return k, ok && (k.Op == OpZextW || k.Op == OpSextW)
}

// wordOf is the word of a wrapped operator's operand x: the word the
// operator before it made, or its low 64 bits, guarded to be a BigInt's.
func (b *builder) wordOf(x *Value, gd *guarder) *Value {
	if w := b.words[x]; w != nil {
		return w
	}
	return gd.guard(OpBigLow, Uint64, ir.GuardExit, x)
}

// wrapOp makes in, at pc, a wrapped operator (wraps), of its operands'
// words: its slot holds a placeholder no state may name until the
// operator or the call that takes it does (frameState). The first of a
// region's begins it, its state the one its guards and the call's exit to.
func (b *builder) wrapOp(blk *Block, pc int, in ir.Instruction, gd *guarder) {
	f := b.f
	if b.region == nil {
		b.region = b.rootState()
	}
	if b.words == nil {
		b.words = map[*Value]*Value{}
	}
	x := b.wordOf(b.read(in.Left.Slot, blk), gd)
	var w *Value
	if in.Operator == ir.Shl {
		w = f.newValue(blk, OpShlW, Uint64, x)
		w.Index = b.wrapCount(pc, in.Right.Slot)
	} else {
		y := b.wordOf(b.read(in.Right.Slot, blk), gd)
		op := OpAddW
		switch in.Operator {
		case ir.Sub:
			op = OpSubW
		case ir.Mul:
			op = OpMulW
		case ir.BitAnd:
			op = OpAndW
		case ir.BitOr:
			op = OpOrW
		case ir.BitXor:
			op = OpXorW
		}
		w = f.newValue(blk, op, Uint64, x, y)
	}
	ph := f.newValue(blk, OpConst, Tagged)
	ph.Const = ir.Value{Kind: ir.Uninitialized}
	b.words[ph] = w
	b.assign(in.Dest, blk, ph)
}

// asNCall makes BigInt.asUintN(n, x) or asIntN's, the call at pc (asN), as
// V8 reduces it: checked to call the function, x's low bits -- a wrapped
// operator's word, or x's, guarded to be a BigInt -- cut to the width,
// boxed. It ends a region of wrapped operators (wraps).
func (b *builder) asNCall(blk *Block, pc int, k Intrinsic, gd *guarder) {
	f := b.f
	cs, _ := b.callSlotsOf(pc, 2, true)
	x := b.read(cs.arg+1, blk)
	w := b.words[x]
	kind := ir.HostExit
	if w != nil {
		// Its state is the region's, before the operators: Go makes them
		// over again, and the call, only once the code is compiled for
		// the function it calls now.
		kind = ir.GuardExit
	}
	object := gd.guard(OpObjectOf, Ptr, kind, b.read(cs.fn, blk))
	same := gd.guard(OpSameObject, None, kind, object)
	same.Const = ir.Value{Bits: uint64(k.Callee)}
	if w == nil {
		w = gd.guard(OpBigLow, Uint64, ir.HostExit, x)
	}
	b.region, b.words = nil, nil
	var r *Value
	switch {
	case k.Fn == 0:
		r = f.newValue(blk, OpConstI64, Int64)
	case k.Op == OpZextW:
		r = f.newValue(blk, OpZextW, Uint64, w)
		r.Index = k.Fn
	default:
		r = f.newValue(blk, OpSextW, Int64, w)
		r.Index = k.Fn
	}
	b.assign(cs.dest, blk, b.bigBoxed(blk, r))
}

// bigOfCall makes BigInt(x), the call at pc, of a number, as V8 reduces
// it: checked to call the function, x checked to be an integer in the
// int64 range (OpBigOfF64), boxed; any other x is Go's call.
func (b *builder) bigOfCall(blk *Block, pc int, k Intrinsic, gd *guarder) {
	cs, _ := b.callSlotsOf(pc, 1, false)
	object := gd.guard(OpObjectOf, Ptr, ir.HostExit, b.read(cs.fn, blk))
	same := gd.guard(OpSameObject, None, ir.HostExit, object)
	same.Const = ir.Value{Bits: uint64(k.Callee)}
	x := gd.guard(OpUnboxF64, Float64, ir.HostExit, b.read(cs.arg, blk))
	r := gd.guard(OpBigOfF64, Int64, ir.HostExit, x)
	b.assign(cs.dest, blk, b.bigBoxed(blk, r))
}

// BigInt blocks a call of Go that makes a BigInt's operator may give back
// once it has made its result (CallSite's Release), as the interpreter gives
// back those of its fresh operands and of a local holding its values alone
// (the VM's bigRelease): the left operand, the right one -- each an
// operator's result that only the call takes -- and the value of the local
// the result is stored to next, which holds its values alone, the call's
// third operand, the result marked as the local's alone.
const (
	ReleaseLeft = 1 << iota
	ReleaseRight
	ReleaseOld
)

// BigIntRecycleFeedback is Feedback that says which of a function's first
// 64 locals hold their values alone, read only as operands of operators
// whose results are values of their own (the VM's regSoleRegisters), and
// whether its code may give BigInts' blocks back at all: not a generator's
// or an async function's, whose frames suspend.
type BigIntRecycleFeedback interface {
	BigIntSole() (sole uint64, ok bool)
}

// bigRelease is what the call of Go that makes in, a BigInt's operator at
// pc of the root, may give back (CallSite's Release), and the local's value
// it passes for it, or nil: of a site that met BigInts (BigIntFeedback),
// as the register compiler marks its operators (bytecode.RArithFreshB,
// RArithFreshC and RArithOwnA).
func (b *builder) bigRelease(blk *Block, pc int, in ir.Instruction) (uint8, *Value) {
	rf, ok := b.fb.(BigIntRecycleFeedback)
	fb := b.bigFeedback()
	if !ok || fb == nil || b.cur != b.root || !fb.BigInt(pc) || in.Left.Slot < 0 || in.Right.Slot < 0 {
		return 0, nil
	}
	if !b.soleAsked {
		b.sole, b.soleOK = rf.BigIntSole()
		b.soleAsked = true
	}
	if !b.soleOK {
		return 0, nil
	}
	var r uint8
	if b.bigFresh(pc, in.Left.Slot) {
		r |= ReleaseLeft
	}
	if in.Right.Slot != in.Left.Slot && b.bigFresh(pc, in.Right.Slot) {
		r |= ReleaseRight
	}
	if k, ok := b.bigOwner(pc, in); ok && k < 64 && b.sole&(1<<uint(k)) != 0 {
		return r | ReleaseOld, b.read(k, blk)
	}
	return r, nil
}

// bigArith reports whether op is an operator whose result is a value of
// its own: arithmetic, bitwise, a shift.
func bigArith(op ir.Operator) bool {
	switch op {
	case ir.Add, ir.Sub, ir.Mul, ir.Div, ir.Mod, ir.Pow, ir.BitAnd, ir.BitOr, ir.BitXor, ir.Shl, ir.Shr:
		return true
	}
	return false
}

// bigFresh reports whether slot, an operand of the instruction at pc,
// holds the result of an operator (bigArith) that nothing but that
// instruction takes: an operand slot an operator wrote earlier in the
// block, which no instruction since has read or moved -- each since kept
// to the slots past it, by the stack's depths.
func (b *builder) bigFresh(pc, slot int) bool {
	p := b.p
	if p.Origin != nil {
		return b.regBigFresh(pc, slot)
	}
	d := slot - p.Locals
	if d < 0 {
		return false
	}
	for k := pc - 1; k >= 0; k-- {
		if b.blockAt[k+1] != nil || !reachable(p, k) {
			return false
		}
		c := p.Code[k]
		before, after := p.Maps[k].Depth, p.Maps[k+1].Depth
		if c.Op == ir.Binary && c.Dest == slot && after == d+1 && before >= d && before <= d+2 {
			// The operator that made it: of two operands on the stack, of
			// one and a local or a constant, or of a local and a constant.
			return bigArith(c.Operator)
		}
		if c.Left.Slot == slot || c.Right.Slot == slot || c.Third.Slot == slot {
			return false
		}
		switch {
		case c.Op == ir.Swap || c.Op == ir.Insert2 || c.Op == ir.Insert3:
			return false
		case before >= d+1 && after >= d+2:
			// What it pops and pushes is past the slot.
		case before >= d+1 && after == d+1 && (c.Op == ir.Nop || c.Op == ir.Copy && c.Dest < p.Locals):
			// A drop, or a store to a local, of what is past it.
		default:
			return false
		}
	}
	return false
}

// regBigFresh is bigFresh in a register program, whose operators write
// registers, not a stack: slot, an operand of the instruction at pc, is a
// register an operator (bigArith), its register instruction's whole
// lowering, wrote earlier in the block, which no instruction since has
// read or written -- each an operator, a copy of other slots or a
// constant's load into another -- and which
// nothing reads after pc before writing it (ir.Program's Live), or which
// the instruction itself writes, its result replacing the operand -- a
// temporary's t = t * x. Not one of the registers that hold their values
// alone (BigIntSole), the bindings, whose values are given back where an
// operator writes the register next (bigOwner's ReleaseOld): both would
// give the block back twice.
func (b *builder) regBigFresh(pc, slot int) bool {
	p := b.p
	if slot < 0 || slot >= p.Regs || p.IsCaptured(slot) || !regWhole(p, pc) || pc+1 >= len(p.Code) ||
		p.Code[pc].Dest != slot && p.LiveAt(pc+1, slot) || slot < 64 && b.sole&(1<<uint(slot)) != 0 {
		return false
	}
	touches := func(c ir.Instruction) bool {
		return c.Left.Slot == slot || c.Right.Slot == slot || c.Third.Slot == slot || c.Dest == slot || c.ChecksSlot() && c.CheckSlot == slot
	}
	for k := pc - 1; k >= 0; k-- {
		if b.blockAt[k+1] != nil || !reachable(p, k) {
			return false
		}
		c := p.Code[k]
		if c.Op == ir.Binary && c.Dest == slot {
			return bigArith(c.Operator) && regWhole(p, k)
		}
		switch c.Op {
		case ir.Binary, ir.Unary, ir.Copy, ir.Nop, ir.BigIntConst, ir.StringConst:
			// An operator, a copy, or a constant loaded into another
			// register -- 27n in q * (27n * i - 12n), a push the stack
			// form's bigFresh lets by -- between.
			if touches(c) {
				return false
			}
		default:
			return false
		}
	}
	return false
}

// regWhole reports whether the instruction at pc of a register program is
// the whole lowering of its register instruction (ir.Program's Origin).
func regWhole(p *ir.Program, pc int) bool {
	o := p.Origin
	return pc >= 0 && pc < len(o) && (pc == 0 || o[pc-1] != o[pc]) && (pc+1 == len(o) || o[pc+1] != o[pc])
}

// bigOwner is the local the instruction right after pc stores in's result
// to, taking it off the stack: one that checks nothing, whose guard's state would still have the value the
// local held, given back.
func (b *builder) bigOwner(pc int, in ir.Instruction) (int, bool) {
	p := b.p
	if p.Origin != nil {
		// A register program's operator writes its register itself -- s =
		// s * x is one mul into s's -- its value given back once the
		// result is made, the operator its register instruction's whole
		// lowering, which an exit after it does not make again.
		k := in.Dest
		if !regWhole(p, pc) || k < 0 || k >= p.Regs || p.IsCaptured(k) {
			return 0, false
		}
		return k, true
	}
	k := pc + 1
	if k+1 >= len(p.Maps) || b.blockAt[k] != nil || !reachable(p, k) {
		return 0, false
	}
	c := p.Code[k]
	switch {
	case c.Op == ir.Copy && c.Left.Slot == in.Dest && c.Dest >= 0 && c.Dest < p.Locals && !c.Check && p.Maps[k+1].Depth == p.Maps[k].Depth-1:
	case c.Op == ir.StoreLoad && c.Left.Slot == in.Dest && c.Dest >= 0 && c.Dest < p.Locals && !c.Check:
	default:
		return 0, false
	}
	if p.IsCaptured(c.Dest) || c.Dest >= p.UpvalueBase && c.Dest < p.UpvalueBase+p.Upvalues {
		return 0, false
	}
	return c.Dest, true
}
