//go:build (amd64 && !quickjs_blgen_arm64) || quickjs_blgen_amd64

package baseline

import (
	"errors"

	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// Arch is the architecture the compiler makes code for: amd64's, the
// build's own or, with the quickjs_blgen_amd64 tag, another host's, whose
// generator lays amd64's routines (internal/vm/internal/baselinegen).
const Arch = "amd64"

// The amd64 compiler's assembler and its names: the templates of
// amd64_ops.go, amd64_typed.go, amd64_cache.go and amd64_routines.go
// write amd64's instructions with internal/jit/asm/amd64, on the native
// handlers' registers (nativegen's amd64.go). The shared files see Asm,
// Label and XReg alone.

type (
	// Asm is the assembler.
	Asm = amd64.Asm
	// Reg is a general register.
	Reg = amd64.Reg
	// XReg is a floating-point register.
	XReg = amd64.XReg
	// Cond is a condition, after a compare or a test.
	Cond = amd64.Cond
	// Label names a position in the code.
	Label = amd64.Label
	// ALU is an integer operation of two registers, or of one and an
	// immediate.
	ALU = amd64.ALU
	// SSE is a floating-point operation of two registers.
	SSE = amd64.SSE
	// Shift is a shift's kind.
	Shift = amd64.Shift
)

const (
	RAX = amd64.RAX
	RCX = amd64.RCX
	RDX = amd64.RDX
	RBX = amd64.RBX
	RSI = amd64.RSI
	RDI = amd64.RDI
	R8  = amd64.R8
	R9  = amd64.R9
	R10 = amd64.R10
	R11 = amd64.R11
	R12 = amd64.R12
	R13 = amd64.R13
	R14 = amd64.R14
	R15 = amd64.R15
)

const (
	CondO  = amd64.CondO
	CondNO = amd64.CondNO
	CondB  = amd64.CondB
	CondAE = amd64.CondAE
	CondE  = amd64.CondE
	CondNE = amd64.CondNE
	CondBE = amd64.CondBE
	CondA  = amd64.CondA
	CondS  = amd64.CondS
	CondNS = amd64.CondNS
	CondP  = amd64.CondP
	CondNP = amd64.CondNP
	CondL  = amd64.CondL
	CondGE = amd64.CondGE
	CondLE = amd64.CondLE
	CondG  = amd64.CondG
)

const (
	Add  = amd64.Add
	Or   = amd64.Or
	And  = amd64.And
	Sub  = amd64.Sub
	Xor  = amd64.Xor
	Cmp  = amd64.Cmp
	Test = amd64.Test
)

const (
	AddSD   = amd64.AddSD
	MulSD   = amd64.MulSD
	SubSD   = amd64.SubSD
	DivSD   = amd64.DivSD
	UcomiSD = amd64.UcomiSD
	XorPD   = amd64.XorPD
	MovAPD  = amd64.MovAPD
)

const (
	Shl = amd64.Shl
	Shr = amd64.Shr
	Sar = amd64.Sar
)

// cc is a shared branch condition as amd64's names it: the same number.
func (b bcond) cc() Cond { return Cond(b) }

// sse is a shared float operation as amd64's names it.
func (f fop) sse() SSE {
	switch f {
	case fAdd:
		return AddSD
	case fSub:
		return SubSD
	case fMul:
		return MulSD
	}
	return DivSD
}

// alu and shift are a shared bitwise operation as amd64's names it.
func (b bitKind) alu() ALU {
	switch b {
	case bAnd:
		return And
	case bOr:
		return Or
	}
	return Xor
}

func (b bitKind) shift() Shift {
	switch b {
	case bShl:
		return Shl
	case bSar:
		return Sar
	}
	return Shr
}

// TestMarking sets the flags for whether the collector marks, the barrier
// flag in R10's low half: not equal (CondNE) while it does.
func TestMarking(a *Asm) { a.Op(Test, R10, R10, false) }

// StoreCall jumps to the context's routine at ctx+store, which stores RCX
// at [RAX] through the collector's barrier, its way back, cont, in R11;
// every register but the pinned ones, which the caller puts back from the
// context, is gone after it.
func StoreCall(a *Asm, store int32, cont Label) {
	a.LeaLabel(R11, cont)
	a.JmpMem(RDI, store)
}

// Sqrt is dst = the square root of src.
func Sqrt(a *Asm, dst, src XReg) { a.SSEOp(amd64.SqrtSD, dst, src) }

// DivU is RAX = RDX:RAX / src, RDX the remainder, unsigned (RDX 0).
func DivU(a *Asm, src Reg) { a.Div(src) }

// LeaData is dst = the address of l, data the code reads: LeaLabel's, on
// amd64.
func LeaData(a *Asm, dst Reg, l Label) { a.LeaLabel(dst, l) }

// trap is an instruction that faults, past the last instruction.
func (c *Compiler) trap() { c.a.Ud2() }

// words lays v, data the code reads, at l, aligned to 8 bytes.
func (c *Compiler) words(l Label, v ...uint64) {
	c.a.Align(8)
	c.a.Bind(l)
	for _, q := range v {
		c.a.Quad(q)
	}
}

// archState is what amd64's templates keep of a compile: st, the stamps
// of the compile's Layout (amd64Stamps), the process's and shared with
// every other compile of it, set at each compile (archReset); nil where
// the compile emits every sequence itself -- unsized, in a debugging run
// or with NoStamps.
type archState struct {
	st *amd64Stamps
}

// archReset sets the compile's assembler to size its jumps as it emits
// them unless the compile is unsized, and takes the Layout's stamps where
// the compile uses them (archState).
func (c *Compiler) archReset() {
	c.a.Sized = !c.unsized
	if c.a.Sized && DebugX == 0 && !c.noStamps {
		c.arch.st = getAMD64Stamps(c.l)
	} else {
		c.arch.st = nil
	}
}

// archPastReach is false: every jump reaches all of a function's code, and
// a near jump past its byte's reach is the template's to know, not the
// code's size.
func (c *Compiler) archPastReach(int) bool { return false }

func (c *Compiler) archFinish() {}

// archCode is the assembler's code, Finish's (the assembler's own).
func (c *Compiler) archCode() ([]byte, error) { return c.a.Finish() }

// archSteps is the assembler's steps in its rounds of shortening jumps
// (Asm's Steps), which Finish counts (Stats' Steps).
func (c *Compiler) archSteps() int { return c.a.Steps }

// archBytesPerInsn is the code bytes reserved per instruction on amd64:
// enough for dense global/index functions (Mandreel averages ~215 B/i,
// peaking near 255 B/i) so batch reservations and assembler buffers do
// not spill or zone-grow on first runs.
const archBytesPerInsn = 256

// archReserve makes the assembler's buffers ready for n instructions'
// code (reserve): archBytesPerInsn bytes, 12 labels and 14 fixups an
// instruction, and a function's headroom past a piece's -- 1,024 bytes,
// 64 labels and 64 fixups -- for a small one, whose few instructions can
// need more each than a large function's average.
func (c *Compiler) archReserve(n int) {
	need := archBytesPerInsn*n + pieceBytes + 1024
	if d := c.into; d != nil && cap(*d)-len(*d) >= need {
		// The code made in the room CompileInto's buffer has.
		c.a.ReserveInto(&c.z, (*d)[len(*d):len(*d)], 12*n+pieceLabels+64, 14*n+pieceFixups+64)
		return
	}
	c.a.ReserveIn(&c.z, need, 12*n+pieceLabels+64, 14*n+pieceFixups+64)
}

// nearMissed reports whether err is Finish's of a near jump past its
// reach.
func (c *Compiler) nearMissed(err error) bool { return errors.Is(err, amd64.ErrNearJump) }

// jmpNear is a jump to l, which the template knows to be within a byte's
// displacement of it once bound: its short form where the compile sizes
// jumps as it emits them.
func (c *Compiler) jmpNear(l Label) {
	if c.a.Sized {
		c.a.JmpNear(l)
		return
	}
	c.a.Jmp(l)
}

// jccNear is jmpNear's conditional jump.
func (c *Compiler) jccNear(cc Cond, l Label) {
	if c.a.Sized {
		c.a.JccNear(cc, l)
		return
	}
	c.a.Jcc(cc, l)
}

func init() {
	coldFns[ckEntry] = (*Compiler).layEntry
	coldFns[ckIndexTypedStore] = (*Compiler).layIndexTypedStore
	coldFns[ckJmpTo] = (*Compiler).layJmpTo
	coldFns[ckIndexLearn] = (*Compiler).layIndexLearn
	coldFns[ckIndexTyped] = (*Compiler).layIndexTyped
	coldFns[ckLengthStr] = (*Compiler).layLengthStr
	coldFns[ckSetPropOther] = (*Compiler).laySetPropOther
	coldFns[ckStepBound] = (*Compiler).layStepBound
	coldFns[ckTypeofOdd] = (*Compiler).layTypeofOdd
	coldFns[ckPrimRoutine] = (*Compiler).layPrimRoutine
	coldFns[ckProtoRoutine] = (*Compiler).layProtoRoutine
	coldFns[ckMegaWriteRoutine] = (*Compiler).layMegaWriteRoutine
	coldFns[ckMegaRoutine] = (*Compiler).layMegaRoutine
	coldFns[ckZeroWords] = (*Compiler).layZeroWords
	coldFns[ckTypedRoutine] = (*Compiler).layTypedRoutine
	coldFns[ckTypedStoreRoutine] = (*Compiler).layTypedStoreRoutine
	coldFns[ckAppendRoutine] = (*Compiler).layAppendRoutine
	coldFns[ckStrEqRoutine] = (*Compiler).layStrEqRoutine
	coldFns[ckSetRoutine] = (*Compiler).laySetRoutine
	coldFns[ckSlotStoreRoutine] = (*Compiler).laySlotStoreRoutine
	coldFns[ckLearnRoutine] = (*Compiler).layLearnRoutine
	coldFns[ckStepEnd] = (*Compiler).layStepEnd
	coldFns[ckCharCodeWide] = (*Compiler).layCharCodeWide
	coldFns[ckWide32Routine] = (*Compiler).layWide32Routine
	coldFns[ckTypedOutZero] = (*Compiler).layTypedOutZero
	coldFns[ckTypedDivZero] = (*Compiler).layTypedDivZero
	coldFns[ckTypedOutNaN] = (*Compiler).layTypedOutNaN
	coldFns[ckClearRoutine] = (*Compiler).layClearRoutine
	coldFns[ckSpillOf] = (*Compiler).laySpillOf
	coldFns[ckSpillRoutine] = (*Compiler).laySpillRoutine
	coldFns[ckLoadDone] = (*Compiler).layLoadDone
	coldFns[ckLoadFail] = (*Compiler).layLoadFail
	coldFns[ckBigWordsWide] = (*Compiler).layBigWordsWide
	coldFns[ckBigStoreWide] = (*Compiler).layBigStoreWide
	coldFns[ckLearn] = (*Compiler).layLearn
	coldFns[ckLoader] = (*Compiler).layLoader
	coldFns[ckMegaRead] = (*Compiler).layMegaRead
	coldFns[ckNaNWord] = (*Compiler).layNaNWord
	coldFns[ckOwnedCont] = (*Compiler).layOwnedCont
	coldFns[ckPrimMethod] = (*Compiler).layPrimMethod
	coldFns[ckRecvStore] = (*Compiler).layRecvStore
	coldFns[ckRoutine2] = (*Compiler).layRoutine2
	coldFns[ckSpent] = (*Compiler).laySpent
	coldFns[ckToHandler] = (*Compiler).layToHandler
	coldFns[ckWide32] = (*Compiler).layWide32
	coldFns[ckWord] = (*Compiler).layWord
	coldFns[ckDictRoutine] = (*Compiler).layDictRoutine
	coldFns[ckDictWriteRoutine] = (*Compiler).layDictWriteRoutine
	coldFns[ckDictMissRoutine] = (*Compiler).layDictMissRoutine
	coldFns[ckDictWriteMissRoutine] = (*Compiler).layDictWriteMissRoutine
	coldFns[ckDictHolder] = (*Compiler).layDictHolder
	coldFns[ckEpochs] = (*Compiler).layEpochs
}

// archRelease lets go of what the architecture's state holds of the zone.
func (c *Compiler) archRelease() {}
