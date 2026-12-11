//go:build amd64 || arm64

package baseline

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The BigInt templates' choice, which the architectures share; each
// architecture's templates make the code (amd64_bigint.go,
// arm64_bigint.go). A BigInt the templates take is one held in its Value
// (vm's shortBig): of the int64 range, or one past it, below 2^64 in
// magnitude, a 128-bit two's complement integer once unpacked. Any other
// -- a BigInt on the heap, a result past that range, a division by zero, a
// shift past 63 -- is a miss, its handler's, which goes to Go where the
// interpreter's handler would.

// bigKind is an operation the BigInt templates make.
type bigKind uint8

const (
	bigAdd bigKind = iota + 1
	bigSub
	bigMul
	bigAnd
	bigOr
	bigXor
	bigShl
	bigSar
	bigDiv
	bigMod
)

// bigKinds are the operators of two registers that have a BigInt
// template.
var bigKinds = table(map[bytecode.ROp]bigKind{
	bytecode.RAdd:    bigAdd,
	bytecode.RSub:    bigSub,
	bytecode.RMul:    bigMul,
	bytecode.RBitAnd: bigAnd,
	bytecode.RBitOr:  bigOr,
	bytecode.RBitXor: bigXor,
	bytecode.RShl:    bigShl,
	bytecode.RShr:    bigSar,
})

// bigSite reports whether the operator at pc has met BigInts and nothing
// else: its operand lattice byte has the bits of BigInts of the int64
// range or of others -- one past it held in its Value, or one on the heap
// -- and no other's.
func (c *Compiler) bigSite(pc int) bool {
	l := c.l
	if pc >= len(c.t.Lattice) || l.LatticeBig64 == 0 {
		return false
	}
	big := l.LatticeBig64 | l.LatticeBigHeap
	b := c.t.Lattice[pc] & (l.LatticeOther | l.LatticeInt32 | l.LatticeNumber)
	return b&big != 0 && b&^big == 0
}

// bigHeap reports whether the BigInt site at pc has met BigInts past the
// int64 range, which its code may not take (goMiss).
func (c *Compiler) bigHeap(pc int) bool {
	return pc < len(c.t.Lattice) && c.t.Lattice[pc]&c.l.LatticeBigHeap != 0
}

// goMiss is the way of an operator at a BigInt site whose operand is no
// BigInt the code takes, one on the heap most often: the block's slots
// written back, and the instruction left to Go at once (toExit), or, a
// jump, which counts its back edge, run by its handler.
func (c *Compiler) goMiss(pc int, w bytecode.RInstr, jump bool) Label {
	a := &c.a
	l := a.NewLabel()
	k := coldItem{f: ckGoMiss, l: [5]int32{int32(l)}, pc: int32(pc), w: w, n: c.snapRef()}
	if jump {
		k.b = 1
	}
	c.laterK(k)
	return l
}

// layGoMiss is goMiss's way: k.n's snapshot slots written back, the instruction
// k.w at k.pc Go's at once, or its handler's (k.b 1, a jump).
func (c *Compiler) layGoMiss(k *coldItem) {
	c.a.Bind(k.lab(0))
	c.writeBack(c.snapOf(k.n))
	if k.b != 0 || c.l.ExitSlot == 0 {
		c.toHandler(int(k.pc), k.w)
	} else {
		c.toExit(int(k.pc), k.w)
	}
}

// bigGeneric is the generic path of the BigInt operator w at pc, in its
// code: what its fast path does not make -- an operand on the heap, a
// result past 2^64, a site whose feedback said BigInts of the int64 range
// meeting others -- made by Go's BigInt operator, called with no exit
// (vm's nativeBLBig), which returns into the code at end with the
// registers the block holds kept. Where it makes nothing (an operand no
// BigInt, an operator that throws), the instruction is its handler's,
// the block written back (goMiss).
func (c *Compiler) bigGeneric(pc int, w bytecode.RInstr, end Label) Label {
	if c.l.BLBigFn == 0 {
		return c.goMiss(pc, w, false)
	}
	a := &c.a
	l := a.NewLabel()
	fail := c.goMiss(pc, w, false)
	c.laterK(coldItem{f: ckBigGeneric, l: labs(l, fail, end), pc: int32(pc), w: w})
	return l
}

// layBigGeneric is bigGeneric's path: Go's BigInt operator called for
// k.w at k.pc, on at k's label 2, its label 1 where it makes nothing.
func (c *Compiler) layBigGeneric(k *coldItem) {
	c.a.Bind(k.lab(0))
	c.lightCall(int(k.pc), k.w, c.l.BLBigFn, k.lab(1), k.lab(2))
}

// bigRule reports whether the code may make the BigInt operator at pc
// itself, and whether its operands and its result may be past the int64
// range (wide). A runtime that reads no feedback (Plain) records nothing:
// the code makes all it can. One whose optimizing tier reads the slow
// paths' marks (vm's regBigOf) has the code make only what would mark
// nothing new: a compare where the site has a mark, an operation of the
// int64 range to one where the site has that range's.
func (c *Compiler) bigRule(pc int, compare bool) (own, wide bool) {
	if c.t.BigMarks == nil {
		return true, true
	}
	bigs, any := c.t.BigMarks(pc)
	if compare {
		return any, true
	}
	return bigs, false
}

// bigOp compiles the operator w at pc where it is a BigInt site
// (bigSite), and reports whether it did and whether it is one: an
// operator of a BigInt site the templates do not make, or may not
// (bigRule), is its handler's.
func (c *Compiler) bigOp(pc int, w bytecode.RInstr) (owned, site bool) {
	op := w.Op()
	k, ok := bigKinds.get(op)
	if op == bytecode.RBin {
		switch bytecode.Op(w.X()) {
		case bytecode.OpDiv:
			k, ok = bigDiv, true
		case bytecode.OpMod:
			k, ok = bigMod, true
		}
	}
	cm, isCmp := cmpOps.get(op)
	if !ok && !isCmp {
		return false, false
	}
	if !c.bigSite(pc) {
		return false, false
	}
	own, wide := c.bigRule(pc, isCmp)
	switch {
	case !own:
		return false, true
	case ok:
		return c.bigArith(pc, w, k, wide), true
	case !cm.imm:
		return c.bigCmp(pc, w, cm.swap, cm.cond), true
	}
	return false, true
}

// typedKind reports the typed array element type, of a number, the
// element read's or, where write, the element write's lattice byte at pc
// records alone, which the code reads or writes in line: nothing more to
// record where it meets that type. Float16's and BigInts' are not of
// these.
func (c *Compiler) typedKind(pc int, write bool) (uint8, bool) {
	l := c.l
	if pc >= len(c.t.Lattice) {
		return 0, false
	}
	b := c.t.Lattice[pc]
	var kind uint8
	switch {
	case write && b&l.ElemWroteTyped != 0 && b&l.ElemWroteSeveral == 0 && b&l.ElemWroteKind != 0:
		kind = b&l.ElemWroteKind - 1
	case !write && b&l.ElemKinded != 0 && b&l.ElemSeveral == 0 && b&l.ElemKindMask != 0:
		kind = (b&l.ElemKindMask)>>l.ElemKindShift - 1
	default:
		return 0, false
	}
	switch kind {
	case l.ElemF64, l.ElemF32, l.ElemI32, l.ElemU32, l.ElemI16, l.ElemU16, l.ElemI8, l.ElemU8, l.ElemU8C:
		return kind, true
	}
	return 0, false
}

// bigElemKind reports the BigInt element type, BigInt64Array's or
// BigUint64Array's, the element read's or, where write, the element
// write's lattice byte at pc records alone, which the code reads or
// writes itself: nothing more to record where it meets that type.
func (c *Compiler) bigElemKind(pc int, write bool) (uint8, bool) {
	l := c.l
	if pc >= len(c.t.Lattice) {
		return 0, false
	}
	b := c.t.Lattice[pc]
	var kind uint8
	switch {
	case write && b&l.ElemWroteTyped != 0 && b&l.ElemWroteSeveral == 0 && b&l.ElemWroteKind != 0:
		kind = b&l.ElemWroteKind - 1
	case !write && b&l.ElemKinded != 0 && b&l.ElemSeveral == 0 && b&l.ElemKindMask != 0:
		kind = (b&l.ElemKindMask)>>l.ElemKindShift - 1
	default:
		return 0, false
	}
	return kind, kind == l.ElemBigI64 || kind == l.ElemBigU64
}
