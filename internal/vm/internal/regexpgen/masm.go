package regexpgen

// Macro-assembler shared by the RegExp glue emitters across amd64 and arm64.
// Mirrors internal/regexp/native_masm.go: one portable emitter drives both
// architectures with identical semantics, guards, and the engine heap's
// barriers.

type vreg uint8

const (
	// rRX is DI (amd64) / X0 (arm64): abi.Context on entry/exit, and
	// *jitRegExpScratch throughout the body (preserved across pattern code,
	// element barrier, and refillMatch calls).
	rRX vreg = iota
	// r0 is AX (amd64) / X15 (arm64): back address on entry/exit, elemBarrier
	// store Ref, refillMatch return address.
	r0
	// r1 is CX (amd64) / X17 (arm64): st (*abi.GoCallState) on entry,
	// rememberObj owner Ref / elemBarrier index, refillMatch count n.
	r1
	r2
	r3
	r4
	r5
	r6
	r7
	// r8 is R11 (amd64) / X16 (arm64): result Value word on exit, barrier
	// return address.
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
	// Align pads the code to a multiple of n bytes, a power of two at most
	// 64, with code that does nothing.
	Align(n int)
	// AlignNops is Align with NOPs alone, never a jump over them.
	AlignNops(n int)
	Offset(l label) int
	// Len is the number of bytes laid so far, before Finish.
	Len() int
	Finish() ([]byte, error)

	Load(dst, base vreg, disp int32)
	LoadU32(dst, base vreg, disp int32)
	LoadS32(dst, base vreg, disp int32)
	LoadU16(dst, base vreg, disp int32)
	LoadU8(dst, base vreg, disp int32)
	LoadIdx8(dst, base, idx vreg)
	LoadIdx16(dst, base, idx vreg)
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
	ShiftReg(dir shift, dst, amt vreg, wide bool) // dst = dst shift amt (amt masked to 6 bits)
	ImulImm(dst, src vreg, imm int32)

	Jmp(l label)
	Jcc(c cond, l label)
	JmpReg(r vreg)

	// Floating-point conversions for ToLength and Int(caps[0]):
	MovGPRToF(dst freg, src vreg)
	MovFToGPR(dst vreg, src freg)
	// CvtI64ToF converts signed int64 in src to float64 in dst.
	CvtI64ToF(dst freg, src vreg)
	// CvtFToI64Trunc converts float64 in src (already verified in [0, maxStringLength])
	// to signed int64 in dst via truncation toward zero.
	CvtFToI64Trunc(dst vreg, src freg)
	// FCmpZero compares float64 in a with 0.0 and jumps to nanOrLE if a is NaN or <= 0.0.
	FCmpLEZeroOrNaN(a freg, nanOrLE label)
	// FCmpGT compares float64 in a with float64 in b and jumps to gt if a > b.
	FCmpGT(a, b freg, gt label)

	// 128-bit SIMD literal search helpers (SSE2 on amd64, NEON on arm64).
	// VSplat8/VSplat16 broadcast the low 8/16 bits of src across all lanes of dst.
	VSplat8(dst freg, src vreg)
	VSplat16(dst freg, src vreg)
	// VScan32Eq8 scans 32 bytes at [ptr..ptr+32) for byte needle; clobbers r0.
	VScan32Eq8(ptr vreg, needle freg, hit label)
	// VFirst32Eq8, at VScan32Eq8's hit, leaves the offset of the first
	// matching byte in r0; clobbers tmp.
	VFirst32Eq8(tmp vreg)
	// VScan32Eq16 scans 16 uint16s (32 bytes) at [ptr..ptr+32) for uint16 needle; clobbers r0.
	VScan32Eq16(ptr vreg, needle freg, hit label)
	// VScan32Eq8Pair scans 32 bytes at [ptr..ptr+32) for byte lo or up; clobbers r0.
	VScan32Eq8Pair(ptr vreg, lo, up freg, hit label)
}

func newMasm(arch string) masm {
	switch arch {
	case "amd64":
		return &flowMasm{masm: newAMD64Masm()}
	case "arm64":
		return &flowMasm{masm: newARM64Masm()}
	default:
		return nil
	}
}

// flowMasm lays code with an assembler, and notes whether the code laid so
// far runs on into what is laid next: an alignment's padding that a path
// runs into is NOPs alone (AlignNops), run once on each entry, where
// padding no path enters may be a jump over them.
type flowMasm struct {
	masm
	// ended is Len where the code last ended in a jump (Jmp, JmpReg) or
	// a padding laid there: where Len is still ended, no path runs on
	// into what is laid next. The code's start is entered by none.
	ended int
}

func (m *flowMasm) Jmp(l label) {
	m.masm.Jmp(l)
	m.ended = m.Len()
}

func (m *flowMasm) JmpReg(r vreg) {
	m.masm.JmpReg(r)
	m.ended = m.Len()
}

func (m *flowMasm) Align(n int) {
	if m.Len() != m.ended {
		m.masm.AlignNops(n)
		return
	}
	m.masm.Align(n)
	m.ended = m.Len()
}
