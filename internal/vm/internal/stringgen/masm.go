package stringgen

// Macro-assembler shared by the native string routine emitters across amd64
// and arm64. One portable emitter drives both architectures with identical
// semantics, guards, and write barriers.

type vreg uint8

const (
	// rS is DI (amd64) / X0 (arm64): abi.Context on entry/exit, and
	// *jitStringScratch throughout the body (preserved across storeRef and
	// jitStrRefillStub calls).
	rS vreg = iota
	// r0 is AX (amd64) / X15 (arm64): back address on entry/exit, storeRef
	// slot address, refill return address.
	r0
	// r1 is CX (amd64) / X17 (arm64): st (*abi.GoCallState) on entry,
	// storeRef value, refill action code, shift count on amd64.
	r1
	r2
	r3
	r4
	r5
	r6
	r7
	// r8 is R11 (amd64) / X16 (arm64): storeRef return address.
	r8
	r9
	r10
	r11
	numVregs
)

type freg uint8

const (
	f0 freg = iota
	f1
)

type cond uint8

const (
	condE cond = iota
	condNE
	condA  // unsigned >
	condAE // unsigned >=
	condB  // unsigned <
	condBE // unsigned <=
	condS  // negative
	condNS
	condL // signed <
	condGE
	condLE
	condG
)

type alu uint8

const (
	aluAdd alu = iota
	aluSub
	aluAnd
	aluOr
	aluXor
	aluCmp
	aluTest
)

type shift uint8

const (
	shiftLeft shift = iota
	shiftRight
)

type label int

type masm interface {
	NewLabel() label
	Bind(l label)
	Align(n int)
	Offset(l label) int
	Finish() ([]byte, error)

	Load(dst, base vreg, disp int32)
	LoadU32(dst, base vreg, disp int32)
	LoadS32(dst, base vreg, disp int32)
	LoadU16(dst, base vreg, disp int32)
	LoadU8(dst, base vreg, disp int32)
	LoadIdx8(dst, base, idx vreg)
	LoadIdx64(dst, base, idx vreg)

	Store(base vreg, disp int32, src vreg)
	Store32(base vreg, disp int32, src vreg)
	Store16(base vreg, disp int32, src vreg)
	Store8(base vreg, disp int32, src vreg)
	StoreImm(base vreg, disp int32, imm int32)

	MovRR(dst, src vreg)
	MovImm(dst vreg, v uint64)
	Lea(dst, base vreg, disp int32)
	LeaLabel(dst vreg, l label)

	Op(op alu, dst, src vreg, wide bool)
	OpImm(op alu, dst vreg, imm int32, wide bool)
	ShiftImm(dir shift, dst vreg, n uint8, wide bool)
	ShiftReg(dir shift, dst, amt vreg, wide bool)
	Mul(dst, src vreg)
	ImulImm(dst, src vreg, imm int32)

	Jmp(l label)
	Jcc(c cond, l label)
	JmpReg(r vreg)

	MovGPRToF(dst freg, src vreg)
	MovFToGPR(dst vreg, src freg)
	CvtI64ToF(dst freg, src vreg)
	CvtFToI64Trunc(dst vreg, src freg)
}

func newMasm(arch string) masm {
	switch arch {
	case "amd64":
		return newAMD64Masm()
	case "arm64":
		return newARM64Masm()
	default:
		return nil
	}
}
