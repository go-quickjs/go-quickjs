package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// latticeAMD64 records op's operands' kinds in the top frame's lattice
// byte of the instruction, RBX's (lattice.go), where the cc's lattice has
// one, as V8's interpreter updates a site's feedback: the byte's address
// in RCX, each register operand's word loaded -- the last's into R8, the
// first of two's into RDX, where they stay for the BigInts' marks -- and
// a test of the byte for what they are, so that a site that has met what
// it meets costs no store. Numbers are so where the byte has any number's
// bit, or an int32's where the other operand is an immediate, which is
// one: one test for both operands. BigInts in the int64 range, both where
// there are two, are so where the byte has their bit: one compare of the
// words ANDed, out of line, and one test. Anything else is learned out of
// line, operand by operand, in the code tail returns, which the caller
// lays after the handler's last jump: whether a number is an int32 is
// found, by converting it, only where the byte has no number's bit, the
// first time; an int32's site that meets a double later learns it where
// its speculation fails (package vm's jitLatticeWiden, at the
// deoptimization). It uses RCX, RDX, RSI, R8, R9, X0 and X1, which plain's
// handlers set before they read them, and keeps RAX, the instruction, and
// the pinned registers.
//
// The code goes on after it where the cc has no lattice of the
// instruction, where the operands are numbers, and where it has found or
// learned anything else -- but where x, an operator's whose BigInts' marks
// (feedbackBigAMD64) look for two BigInts, says: x.none where there is no
// lattice, the words not loaded; x.known where both are BigInts held in
// their Values; x.check where the operands are not numbers, their words
// to be looked at. Where they are numbers, which are not two BigInts, the
// caller goes on in plain's handler.
func latticeAMD64(a *Asm, op bytecode.ROp, x *latticeExitsAMD64) (tail func()) {
	latticeKinds()
	lsbs, imm := latticeForm(op)
	words := latticeWordsAMD64(len(lsbs))
	ops := latticeOps()
	done := a.NewLabel()
	none, known, check := done, done, done
	if x != nil {
		none, known, check = x.none, x.known, x.check
	}
	tagged, numbers := a.NewLabel(), a.NewLabel()
	// The byte: the register pc's, (RBX - codeBase) / 8, if the lattice
	// has it.
	a.Load(R9, RDI, ncCC)
	latticeByteAMD64(a, ops, 0, none)
	for i, lsb := range lsbs {
		// The register's word: its index times 16 in the window.
		latticeRegAMD64(a, words[i], lsb)
	}
	// Numbers, below the least tag, R10, whose low bit, the barrier's
	// flag, no tag's word is told by.
	for _, w := range words {
		a.Op(Cmp, w, R10, true)
		a.Jcc(CondAE, tagged)
	}
	numberBits := latticeInt32 | latticeNumber
	if imm {
		numberBits = latticeInt32
	}
	a.TestMem8(RCX, 0, numberBits)
	a.Jcc(CondE, numbers)
	a.Bind(done)
	return func() {
		// An operand that is no number: BigInts in the int64 range that
		// the byte has met, or each operand's kind, learned as numbers
		// the byte lacks a bit of are, operand by operand, a number where
		// the byte has no number's bit by then.
		general := a.NewLabel()
		a.Bind(tagged)
		w := words[0]
		if len(words) == 2 {
			a.MovRR(R9, RDX)
			a.Op(And, R9, R8, true)
			w = R9
		}
		a.MovImm(RSI, shortIntBase)
		a.Op(Cmp, w, RSI, true)
		a.Jcc(CondB, general)
		a.TestMem8(RCX, 0, latticeBig64)
		a.Jcc(CondE, general)
		if imm {
			a.TestMem8(RCX, 0, latticeInt32)
			a.Jcc(CondE, general)
		}
		a.Jmp(known)
		a.Bind(general)
		a.Bind(numbers)
		for _, w := range words {
			next, tag := a.NewLabel(), a.NewLabel()
			a.Op(Cmp, w, R10, true)
			a.Jcc(CondAE, tag)
			a.TestMem8(RCX, 0, latticeInt32|latticeNumber)
			a.Jcc(CondNE, next)
			latticeNumberAMD64(a, w)
			latticeLearnAMD64(a, next)
			a.Bind(tag)
			latticeTagAMD64(a, w)
			latticeLearnAMD64(a, next)
			a.Bind(next)
		}
		latticeImmAMD64(a, imm)
		a.Jmp(check)
	}
}

// latticeStepAMD64 records, at a step-and-branch whose partner, the
// compare-and-branch at pc+1, has a lattice (lattice.go,
// latticeStepPartner), the partner's operands' kinds in the partner's
// byte, RBX's next, as the partner's own handler (latticeAMD64) would
// record them were it to run: the counter as the step leaves it, R[A] +
// k, and the bound, R[B] or the immediate. It records only where plain's
// handler of the step makes the comparison itself -- the counter and a
// register bound numbers -- and leaves the rest to the partner, at which
// plain's step, or its slow function, goes on there. Numbers cost one
// test of the byte; the stepped counter's kind is found, the step made in
// X0, only where the byte has no number's bit, in the code tail returns,
// which the caller lays after the handler's last jump. It uses RCX, RDX,
// RSI, R8, R9, X0 and X1, which plain's handlers set before they read
// them, and keeps RAX, the instruction, and the pinned registers; the
// code goes on after it.
func latticeStepAMD64(a *Asm, partner bytecode.ROp) (tail func()) {
	latticeKinds()
	lsbs, imm := latticeForm(partner)
	words := latticeWordsAMD64(len(lsbs))
	ops := latticeOps()
	done, learn := a.NewLabel(), a.NewLabel()
	// The partner's byte: the register pc's, (RBX - codeBase) / 8, and
	// one, if the lattice has it.
	a.Load(R9, RDI, ncCC)
	latticeByteAMD64(a, ops, 1, done)
	// The counter, the first, and the bound where it is a register, the
	// partner's A and B, which are the step's.
	for i, lsb := range lsbs {
		latticeRegAMD64(a, words[i], lsb)
	}
	// What is no number the partner records.
	for _, w := range words {
		a.Op(Cmp, w, R10, true)
		a.Jcc(CondAE, done)
	}
	numberBits := latticeInt32 | latticeNumber
	if imm {
		numberBits = latticeInt32
	}
	a.TestMem8(RCX, 0, numberBits)
	a.Jcc(CondE, learn)
	a.Bind(done)
	return func() {
		// Each number's kind where the byte has no number's bit by then,
		// the counter's once stepped, and the immediate's.
		a.Bind(learn)
		for i, w := range words {
			next := a.NewLabel()
			a.TestMem8(RCX, 0, latticeInt32|latticeNumber)
			a.Jcc(CondNE, next)
			if i == 0 {
				// k: X's bits 8 to 14, sign-extended, as the step adds it.
				a.MovQToX(0, w)
				a.MovRR(RSI, RAX)
				a.ShiftImm(Shl, RSI, 49, true)
				a.ShiftImm(Sar, RSI, 57, true)
				a.Cvtsi2sd(1, RSI, true)
				a.SSEOp(AddSD, 0, 1)
				a.MovQFromX(w, 0)
			}
			latticeNumberAMD64(a, w)
			latticeLearnAMD64(a, next)
			a.Bind(next)
		}
		latticeImmAMD64(a, imm)
		a.Jmp(done)
	}
}

// latticeExitsAMD64 are where an operator's lattice code (latticeAMD64)
// goes on to its BigInts' marks.
type latticeExitsAMD64 struct {
	// none: the cc has no lattice of the instruction; the operands'
	// words are not loaded.
	none Label
	// known: both operands are BigInts held in their Values.
	known Label
	// check: the operands' words are loaded, not both numbers.
	check Label
}

// latticeWordsAMD64 are the registers latticeAMD64 loads n operands'
// words into: the last's R8, the first of two's RDX.
func latticeWordsAMD64(n int) []Reg {
	if n == 2 {
		return []Reg{RDX, R8}
	}
	return []Reg{R8}
}

// latticeImmAMD64 learns, where imm, the immediate's kind, an int32's,
// where the byte at RCX lacks it.
func latticeImmAMD64(a *Asm, imm bool) {
	if !imm {
		return
	}
	next := a.NewLabel()
	a.TestMem8(RCX, 0, latticeInt32)
	a.Jcc(CondNE, next)
	a.MovImm(RSI, uint64(latticeInt32))
	latticeLearnAMD64(a, next)
	a.Bind(next)
}

// latticeLearnAMD64 ORs ESI's kind into the byte at RCX, where it lacks
// it, and jumps to next. It uses R9.
func latticeLearnAMD64(a *Asm, next Label) {
	a.LoadU8(R9, RCX, 0)
	a.Op(Test, R9, RSI, false)
	a.Jcc(CondNE, next)
	a.Op(Or, R9, RSI, false)
	a.Store8(RCX, 0, R9)
	a.Jmp(next)
}

// latticeNumberAMD64 puts in ESI the kind of the number whose word is w,
// as package vm's jitLatticeKind finds it: an int32 where truncated to
// one and back it is itself, but -0, which an int32 has none of. It uses
// R9, X0 and X1.
func latticeNumberAMD64(a *Asm, w Reg) {
	double, have := a.NewLabel(), a.NewLabel()
	a.MovQToX(0, w)
	a.Cvttsd2si32(R9, 0)
	a.Cvtsi2sd(1, R9, false)
	a.SSEOp(UcomiSD, 0, 1)
	a.Jcc(CondNE, double)
	a.Jcc(CondP, double)
	a.MovImm(RSI, uint64(latticeInt32))
	a.Op(Test, R9, R9, false)
	a.Jcc(CondNE, have)
	a.Op(Test, w, w, true)
	a.Jcc(CondNS, have)
	a.Bind(double)
	a.MovImm(RSI, uint64(latticeNumber))
	a.Bind(have)
}

// latticeTagAMD64 puts in ESI the kind of the tagged value whose word is
// w: a BigInt from heapBigBits up, in the int64 range from shortIntBase;
// another tag's kind by its low byte, the oddballs' in a row, a
// string's, or another. It uses R9.
func latticeTagAMD64(a *Asm, w Reg) {
	have, notBig, other := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.MovImm(RSI, uint64(latticeBig64))
	a.MovImm(R9, shortIntBase)
	a.Op(Cmp, w, R9, true)
	a.Jcc(CondAE, have)
	a.MovImm(RSI, uint64(latticeBig))
	a.MovImm(R9, heapBigBits)
	a.Op(Cmp, w, R9, true)
	a.Jcc(CondAE, have)
	a.Bind(notBig)
	a.MovZX8(R9, w)
	a.OpImm(Sub, R9, int32(KindUndefined), false)
	a.MovImm(RSI, uint64(latticeOddball))
	a.OpImm(Cmp, R9, int32(KindBool-KindUndefined), false)
	a.Jcc(CondBE, have)
	a.MovImm(RSI, uint64(latticeString))
	a.OpImm(Cmp, R9, int32(KindString-KindUndefined), false)
	a.Jcc(CondE, have)
	a.Bind(other)
	a.MovImm(RSI, uint64(latticeOther))
	a.Bind(have)
}

// latticeRanAMD64 counts, at a return, in the last byte of the lattice of
// the cc in R9, past its instructions', where it has one, the function's
// runs to their end, up to abi.OperandRuns (package vm's jitLatticeRan).
// It jumps to skip where there is none or the count is full, and uses
// RCX, RDX and R8.
func latticeRanAMD64(a *Asm, skip Label) {
	ops := latticeOps()
	a.Load(R8, R9, ops+8)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, skip)
	a.Load(RCX, R9, ops)
	a.LoadU8Idx(RDX, RCX, R8, -1)
	a.OpImm(Cmp, RDX, abi.OperandRuns, false)
	a.Jcc(CondAE, skip)
	a.OpImm(Add, RDX, 1, false)
	a.Store8Idx(RCX, R8, -1, RDX)
}

// elemLatticeAMD64 records op's receiver's kind, and whether its key is a
// string, in the top frame's lattice byte of the instruction, RBX's
// (lattice.go's element lattice), where the cc's lattice has one: the
// byte's address in RCX, the kinds in EDX, the receiver's word in R8. It
// uses RCX, RDX, RSI, R8 and R9, which plain's handlers set before they
// read them, and keeps RAX, the instruction, and the pinned registers.
func elemLatticeAMD64(a *Asm, op bytecode.ROp) {
	ops := latticeOps()
	done, have, notObj, typed := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(R9, RDI, ncCC)
	latticeByteAMD64(a, ops, 0, done)
	// The receiver, R[B]: a number, an object by its class, a string by
	// its kind, or anything else.
	latticeRegAMD64(a, R8, 32)
	a.MovImm(RDX, uint64(elemOther))
	a.Op(Cmp, R8, R10, true)
	a.Jcc(CondB, have)
	a.CmpMem(R8, RDI, ncObjBits, true)
	a.Jcc(CondNE, notObj)
	a.LoadIdx(R9, R12, RSI, 1, 8)
	a.LoadU8(R9, R9, offObjClass)
	a.OpImm(Cmp, R9, int32(ClassTypedArray), false)
	a.Jcc(CondE, typed)
	for _, k := range []struct {
		class Class
		bit   uint8
	}{{ClassArray, elemArray}, {ClassObject, elemObject}} {
		a.MovImm(RDX, uint64(k.bit))
		a.OpImm(Cmp, R9, int32(k.class), false)
		a.Jcc(CondE, have)
	}
	a.MovImm(RDX, uint64(elemOther))
	a.Jmp(have)
	// A typed array: its element type too, from its view's data
	// (abi.ElemSeenKinded's form), where it has one.
	a.Bind(typed)
	a.MovImm(RDX, uint64(elemTyped))
	a.LoadIdx(R9, R12, RSI, 1, 8)
	a.LoadU16(R8, R9, offObjFlags)
	a.OpImm(And, R8, int32(objHasData), false)
	a.Jcc(CondE, have)
	a.Load(R8, R9, sizeObj+offExtData)
	a.CmpMem(R8, RDI, ncTypedT, true)
	a.Jcc(CondNE, have)
	a.Load(R8, R9, sizeObj+offExtData+8)
	a.LoadU8(R8, R8, offTKind)
	a.OpImm(Add, R8, 1, false)
	a.ShiftImm(Shl, R8, abi.ElemSeenKindShift, false)
	a.OpImm(Or, R8, int32(elemKinded|elemTyped), false)
	a.MovRR(RDX, R8)
	a.Jmp(have)
	a.Bind(notObj)
	a.MovRR(R9, R8)
	a.Op(Xor, R9, R10, true)
	a.ShiftImm(Shr, R9, 16, true)
	a.Jcc(CondNE, have)
	a.MovZX8(R9, R8)
	a.OpImm(Cmp, R9, int32(KindString), false)
	a.Jcc(CondNE, have)
	a.MovImm(RDX, uint64(elemString))
	a.Bind(have)
	if op.ElemLattice() == bytecode.ElemBC {
		// The key, R[C]: whether a string.
		notStr := a.NewLabel()
		a.MovRR(RSI, RAX)
		a.ShiftImm(Shr, RSI, 44, true)
		a.OpImm(And, RSI, 0xFFFF0, false)
		a.LoadIdx(R8, R12, RSI, 1, 0)
		a.Op(Cmp, R8, R10, true)
		a.Jcc(CondB, notStr)
		a.MovRR(R9, R8)
		a.Op(Xor, R9, R10, true)
		a.ShiftImm(Shr, R9, 16, true)
		a.Jcc(CondNE, notStr)
		a.MovZX8(R9, R8)
		a.OpImm(Cmp, R9, int32(KindString), false)
		a.Jcc(CondNE, notStr)
		// A typed array's element type is not recorded beside a
		// string key, whose bit is among the type's.
		plainTyped := a.NewLabel()
		a.MovRR(R8, RDX)
		a.OpImm(And, R8, int32(elemKinded), false)
		a.Jcc(CondE, plainTyped)
		a.MovImm(RDX, uint64(elemTyped))
		a.Bind(plainTyped)
		a.OpImm(Or, RDX, int32(elemKeyString), false)
		a.Bind(notStr)
	}
	// The kinds merged into the byte (lattice.go's element lattice),
	// stored where that changes it.
	plain, merge, kinded, typedPlain := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.LoadU8(R9, RCX, 0)
	a.MovRR(R8, RDX)
	a.OpImm(And, R8, int32(elemKinded), false)
	a.Jcc(CondE, plain)
	a.MovRR(R8, R9)
	a.OpImm(And, R8, int32(elemKinded), false)
	a.Jcc(CondNE, kinded)
	a.MovRR(R8, R9)
	a.OpImm(And, R8, int32(^elemArray), false)
	a.Jcc(CondNE, typedPlain)
	// The site's first typed array, beside Arrays at most: its type.
	a.Op(Or, RDX, R9, false)
	a.Store8(RCX, 0, RDX)
	a.Jmp(done)
	a.Bind(kinded)
	// Its type recorded already: several where this one's is another.
	a.MovRR(R8, R9)
	a.Op(Xor, R8, RDX, false)
	a.OpImm(And, R8, int32(elemKindMask), false)
	a.Jcc(CondE, done)
	a.MovRR(R8, R9)
	a.OpImm(And, R8, int32(elemSeveral), false)
	a.Jcc(CondNE, done)
	a.OpImm(Or, R9, int32(elemSeveral), false)
	a.Store8(RCX, 0, R9)
	a.Jmp(done)
	a.Bind(typedPlain)
	// Past what a typed read is made of: no type recorded.
	a.MovImm(RDX, uint64(elemTyped))
	a.Bind(plain)
	// Anything but an Array, met where the byte records a type, clears
	// the type: the byte's receivers, then this one's ORed in.
	a.MovRR(R8, R9)
	a.OpImm(And, R8, int32(elemKinded), false)
	a.Jcc(CondE, merge)
	a.MovRR(R8, RDX)
	a.OpImm(And, R8, int32(^elemArray), false)
	a.Jcc(CondE, merge)
	a.OpImm(And, R9, int32(elemArray|elemTyped), false)
	a.Bind(merge)
	a.MovRR(R8, R9)
	a.Op(And, R8, RDX, false)
	a.Op(Cmp, R8, RDX, false)
	a.Jcc(CondE, done)
	a.Op(Or, R9, RDX, false)
	a.Store8(RCX, 0, R9)
	a.Bind(done)
}

// elemWriteAMD64 records, in the top frame's lattice byte of the
// instruction, RBX's, the element type of the typed array op stores into,
// R[A] (lattice.go's element writes), where the cc's lattice has one: the
// byte's address in RCX, the typed array's data in R8, the byte's new
// value in RDX. It uses RCX, RDX, RSI, R8 and R9, which plain's handlers
// set before they read them, and keeps RAX, the instruction, and the
// pinned registers.
func elemWriteAMD64(a *Asm, op bytecode.ROp) {
	ops := latticeOps()
	done := a.NewLabel()
	a.Load(R9, RDI, ncCC)
	latticeByteAMD64(a, ops, 0, done)
	// The receiver, R[A]: a typed array's data, its element type.
	latticeRegAMD64(a, R8, 16)
	a.CmpMem(R8, RDI, ncObjBits, true)
	a.Jcc(CondNE, done)
	a.LoadIdx(R9, R12, RSI, 1, 8)
	a.LoadU8(RDX, R9, offObjClass)
	a.OpImm(Cmp, RDX, int32(ClassTypedArray), false)
	a.Jcc(CondNE, done)
	a.LoadU16(RDX, R9, offObjFlags)
	a.OpImm(And, RDX, int32(objHasData), false)
	a.Jcc(CondE, done)
	a.Load(R8, R9, sizeObj+offExtData)
	a.CmpMem(R8, RDI, ncTypedT, true)
	a.Jcc(CondNE, done)
	a.Load(R8, R9, sizeObj+offExtData+8)
	a.LoadU8(RDX, R8, offTKind)
	a.OpImm(Add, RDX, int32(abi.ElemWroteTyped)+1, false)
	// Stored where the byte is not that already: the type where it has
	// none, that it met several where it has another.
	store := a.NewLabel()
	a.LoadU8(R9, RCX, 0)
	a.Op(Cmp, R9, RDX, false)
	a.Jcc(CondE, done)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, store)
	a.MovRR(RDX, R9)
	a.OpImm(Or, RDX, int32(abi.ElemWroteSeveral), false)
	a.Op(Cmp, R9, RDX, false)
	a.Jcc(CondE, done)
	a.Bind(store)
	a.Store8(RCX, 0, RDX)
	a.Bind(done)
}

// latticeStencil is the stencil whose feedback part is being emitted
// (amd64_stencil.go's begin), nil while the handlers are: a stencil's
// lattice byte and operands are constants of its instruction.
var latticeStencil *stencilGen

// latticeByteAMD64 puts in RCX the address of the lattice byte of the
// instruction at RBX, plus plus, going on at none where the cc's lattice
// has none; R9 is the cc. In a stencil, the byte's address is a hole the
// compile fills (holeLattice), the template's lattice made before its
// baseline code.
func latticeByteAMD64(a *Asm, ops int32, plus int, none Label) {
	if st := latticeStencil; st != nil {
		a.MovAddr(RCX, 0x7FFFFFFFFFFFFFF0)
		st.cur.holes = append(st.cur.holes, stencilHolePos{pos: a.Len() - 8, kind: holeLattice, arg: int32(plus)})
		return
	}
	a.MovRR(RCX, RBX)
	a.OpMem(Sub, RCX, RDI, ncCodeBase, true)
	a.ShiftImm(Shr, RCX, 3, true)
	if plus != 0 {
		a.OpImm(Add, RCX, int32(plus), true)
	}
	a.CmpMem(RCX, R9, ops+8, true)
	a.Jcc(CondAE, none)
	a.AddMem(RCX, R9, ops)
}

// latticeRegAMD64 loads into w the number word of the register whose
// field's lowest bit in the instruction is lsb, RSI its offset in the
// window: decoded from RAX, or a stencil's constant.
func latticeRegAMD64(a *Asm, w Reg, lsb uint8) {
	if st := latticeStencil; st != nil {
		kind := map[uint8]uint8{16: holeA16, 32: holeB16, 48: holeC16}[lsb]
		a.MovImm(RSI, 0x7FFF0000)
		st.cur.holes = append(st.cur.holes, stencilHolePos{pos: a.Len() - 4, kind: kind})
	} else {
		a.MovRR(RSI, RAX)
		a.ShiftImm(Shr, RSI, lsb-4, true)
		a.OpImm(And, RSI, 0xFFFF0, false)
	}
	a.LoadIdx(w, R12, RSI, 1, 0)
}
