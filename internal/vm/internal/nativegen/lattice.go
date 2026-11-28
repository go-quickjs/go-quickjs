package nativegen

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The operand lattice (package vm's jit_lattice.go): the feedback
// variant's handler of each arithmetic, comparison and bitwise operation
// (bytecode's LatticeOps) ORs the kinds of the operands it reads
// (abi.Operands) into its instruction's byte of the top frame's lattice,
// the cc's jitRegOps, a byte for each of its register code's
// instructions, by the instruction's register pc, before it goes on in
// plain's handler: V8's interpreter's BinaryOperation and CompareOperation
// feedback, which the JIT's builder speculates on. A kind is found as
// package vm's jitLatticeKind finds it: a number below the least tag,
// an int32 where truncating it to one and back gives it, but -0; a BigInt
// from heapBigBits up, in the int64 range from shortIntBase up; a tag's
// kind otherwise. The handler tests the byte for the kind before it
// stores, as V8's feedback update does, and a number is in it where the
// byte has any number's bit: whether a number is an int32 is found only
// the first time the site meets a number (latticeAMD64). Where the frame's cc has no lattice -- nil, its length 0
// -- nothing is recorded. Plain's handlers have no part of it.

// latticeForm is where in the instruction word op's registers are, by its
// lattice form: each the bit its 16-bit index starts at, A 16, B 32, C
// 48; and whether its other operand is an immediate, an int32's number.
func latticeForm(op bytecode.ROp) (lsbs []uint8, imm bool) {
	switch op.Lattice() {
	case bytecode.LatticeBC:
		return []uint8{32, 48}, false
	case bytecode.LatticeBImm:
		return []uint8{32}, true
	case bytecode.LatticeB:
		return []uint8{32}, false
	case bytecode.LatticeAB:
		return []uint8{16, 32}, false
	case bytecode.LatticeAImm:
		return []uint8{16}, true
	}
	return nil, false
}

// latticeRecords reports whether op's feedback handler records the
// lattice, after its other part (a back edge's count) and before its
// BigInts' marks: one of bytecode's LatticeOps, each of which has a
// native handler of plain's.
func latticeRecords(op bytecode.ROp) bool {
	return op.Lattice() != bytecode.LatticeNone
}

// latticeStepPartner is, of a step-and-branch op (step_jlt and its kin),
// its partner, the compare-and-branch at pc+1, where that has a lattice:
// the step's feedback handler records the partner's operands in the
// partner's byte (latticeStepAMD64), since plain's handler of the step
// makes the partner's comparison itself, and goes on at pc+2 where it
// does not jump, so that the partner, which runs only where the step
// cannot compare, would otherwise record nothing of a loop whose step
// never jumps. A compare is recorded each time it is made, fused or not,
// as V8's interpreter updates a compare's feedback at every
// TestGreaterThan and its kin (interpreter-generator.cc,
// CompareOpWithEmbeddedFeedback), and the builder, which reads the
// partner's byte, never meets one that ran as none.
func latticeStepPartner(op bytecode.ROp) (bytecode.ROp, bool) {
	partner, ok := op.StepPartner()
	return partner, ok && latticeRecords(partner)
}

// latticeNewOps are the lattice's operations feedbackOps has for nothing
// else, appended after the others so that no slot of the table moves
// (slotPlain).
var latticeNewOps = func() []bytecode.ROp {
	var ops []bytecode.ROp
	for _, op := range bytecode.LatticeOps {
		if !slices.Contains(feedbackBaseOps, op) {
			ops = append(ops, op)
		}
	}
	return ops
}()

// latticeOps is the offset of the lattice's slice from the context's cc
// (ccRel): closureCode's jitRegOps, a field of the JIT's.
func latticeOps() int32 {
	return ccRel(off("closureCode.jitRegOps"))
}

// The kinds' bits, abi's.
const (
	latticeInt32   = uint8(abi.OperandInt32)
	latticeNumber  = uint8(abi.OperandNumber)
	latticeOddball = uint8(abi.OperandOddball)
	latticeBig64   = uint8(abi.OperandBigInt64)
	latticeBig     = uint8(abi.OperandBigInt)
	latticeString  = uint8(abi.OperandString)
	latticeOther   = uint8(abi.OperandOther)
)

// latticeKinds checks what the handlers assume of vm's kinds: the
// oddballs' three in a row, which one compare tells.
func latticeKinds() {
	if KindNull != KindUndefined+1 || KindBool != KindUndefined+2 {
		panic("nativegen: the oddballs' kinds are not undefined's, null's and boolean's in a row")
	}
}

// The element lattice: the feedback variant's handler of each element read
// (bytecode's ElemLatticeOps) ORs the kinds of its receiver, and whether
// its key is a string (abi.ElemSeen), into the instruction's byte of the
// same lattice, before it goes on in plain's handler: V8's keyed load
// feedback, the elements kinds and keyed handlers its slot records. A
// receiver is an Array, a typed array or an ordinary object by its class,
// a string by its tag's kind, anything else Other. A typed array's element
// type is recorded too while the byte has met typed arrays, and Arrays at
// most, with no string key (abi.ElemSeenKinded): the first type, or that
// it met several; anything else clears it. The byte is tested for the
// kinds before it is stored, so that a site that has met what it meets
// costs no store; where the cc has no lattice nothing is recorded.

// elemLatticeRecords reports whether op's feedback handler records the
// element lattice.
func elemLatticeRecords(op bytecode.ROp) bool {
	return op.ElemLattice() != bytecode.ElemNone
}

// The element writes' (bytecode's ElemWriteLatticeOps): the feedback
// variant's handler of each records in its instruction's byte the element
// type of a typed array it stores into (abi.ElemWroteTyped, the type plus
// one in the low bits), and ElemWroteSeveral where it met another type
// after, as V8's keyed store records the elements kind it met. A receiver
// of any other class records nothing.

// elemWriteRecords reports whether op's feedback handler records an
// element write's type.
func elemWriteRecords(op bytecode.ROp) bool {
	return op.ElemWriteLattice()
}

// elemNewOps are the element lattice's operations, appended after the
// operand lattice's so that no slot of the table moves (slotPlain), the
// writes' after the reads'.
var elemNewOps = func() []bytecode.ROp {
	var ops []bytecode.ROp
	for _, op := range append(slices.Clone(bytecode.ElemLatticeOps), bytecode.ElemWriteLatticeOps...) {
		if !slices.Contains(feedbackBaseOps, op) && !slices.Contains(latticeNewOps, op) && !slices.Contains(ops, op) {
			ops = append(ops, op)
		}
	}
	return ops
}()

// The element kinds' bits, abi's.
const (
	elemArray     = uint8(abi.ElemSeenArray)
	elemTyped     = uint8(abi.ElemSeenTyped)
	elemString    = uint8(abi.ElemSeenString)
	elemObject    = uint8(abi.ElemSeenObject)
	elemOther     = uint8(abi.ElemSeenOther)
	elemKeyString = uint8(abi.ElemSeenKeyString)
	elemKinded    = uint8(abi.ElemSeenKinded)
	elemSeveral   = uint8(abi.ElemSeenSeveral)
	elemKindMask  = uint8(abi.ElemSeenKindMask)
)
