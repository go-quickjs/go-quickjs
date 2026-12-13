//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import (
	"math"

	a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// The arm64 compiler's assembler and its names: the templates of
// arm64_ops.go, arm64_typed.go, arm64_cache.go and arm64_routines.go write
// arm64's instructions with internal/jit/asm/arm64, on the native handlers'
// registers (nativegen's arm64.go), as amd64's write amd64's. The shared
// files see Asm, Label and XReg alone.
//
// The registers, by their roles, which are amd64's registers' roles where
// the templates have the same routines:
//
//	x0       the instruction word a handler is entered with; the slot a
//	         stored pointer goes to (amd64's RAX)
//	x1       a stored pointer (RCX); a miss's word to its routine
//	x2..x5   amd64's RDX, RSI, R8 and R9
//	x6       a template's temporary, never kept across one of its helpers
//	x7       the barrier flag, read again at every return from Go
//	x8..x14  more of a template's scratch, which the handlers leave alone
//	         nowhere: kept across nothing
//	x15      the routines' way back (amd64's R14), but the owned call's
//	         continuation's, x8: there x15 and x17 hold the value a
//	         return leaves
//	x16      a handler's address, which the dispatch leaves it in; the
//	         barrier's way back
//	x17      the barrier routine's address
//	x19      the instruction's address (RBX)
//	x20..x25 the frame's registers, the table, the closure's caches, the
//	         back-edge budget, the least tag and the context (R12, R13,
//	         R15, R11, R10, RDI)
//
// The code never touches x18, x26, x27 (the encoder's temporary for large
// offsets and immediates), x28, x29 or x30. D0 to D3 are the templates'
// scratch, D4 to D15 the register cache's.

// Arch is the architecture the compiler makes code for: arm64's, the
// build's own or, with the quickjs_blgen_arm64 tag, another host's, whose
// generator lays arm64's routines (internal/vm/internal/baselinegen).
const Arch = "arm64"

type (
	// Asm is the assembler.
	Asm = a64.Asm
	// Reg is a general register.
	Reg = a64.Reg
	// XReg is a floating-point register.
	XReg = a64.FReg
	// Cond is a condition, after a compare or a test.
	Cond = a64.Cond
	// Label names a position in the code.
	Label = a64.Label
)

const (
	x0  Reg = 0
	x1  Reg = 1
	x2  Reg = 2
	x3  Reg = 3
	x4  Reg = 4
	x5  Reg = 5
	x6  Reg = 6
	wbf Reg = 7
	x8  Reg = 8
	x9  Reg = 9
	x10 Reg = 10
	x11 Reg = 11
	x12 Reg = 12
	x13 Reg = 13
	x14 Reg = 14
	lnk Reg = 15
	x16 Reg = 16
	x17 Reg = 17
	ip  Reg = 19
	rgs Reg = 20
	tab Reg = 21
	icr Reg = 22
	bud Reg = 23
	tag Reg = 24
	ctx Reg = 25
	xzr     = a64.ZR
)

const (
	EQ = a64.EQ
	NE = a64.NE
	HS = a64.HS
	LO = a64.LO
	MI = a64.MI
	PL = a64.PL
	VS = a64.VS
	VC = a64.VC
	HI = a64.HI
	LS = a64.LS
	GE = a64.GE
	LT = a64.LT
	GT = a64.GT
	LE = a64.LE
)

// f is the condition of b after a float compare (FCMP), an unordered pair
// below and not equal, as after amd64's UCOMISD: the shared tables' and
// the typed float compares'.
func (b bcond) f() Cond {
	switch b {
	case bcA:
		return GT
	case bcAE:
		return GE
	case bcB:
		return LT
	case bcBE:
		return LE
	case bcNE:
		return NE
	case bcE:
		return EQ
	}
	panic("baseline: no float condition")
}

// i is the condition of b after an integer compare (CMP).
func (b bcond) i() Cond {
	switch b {
	case bcA:
		return HI
	case bcAE:
		return HS
	case bcB:
		return LO
	case bcBE:
		return LS
	case bcE:
		return EQ
	case bcNE:
		return NE
	case bcL:
		return LT
	case bcLE:
		return LE
	case bcG:
		return GT
	case bcGE:
		return GE
	case bcS:
		return MI
	case bcNS:
		return PL
	case bcO:
		return VS
	case bcNO:
		return VC
	}
	panic("baseline: no integer condition")
}

// farith is a shared float operation as arm64's names it.
func (f fop) farith() a64.FOp {
	switch f {
	case fAdd:
		return a64.FAdd
	case fSub:
		return a64.FSub
	case fMul:
		return a64.FMul
	}
	return a64.FDiv
}

// archState is what arm64's templates keep of a compile: the words of
// the addresses its code loads, by address, each a table the assembler
// places within a literal load's reach (LoadTable).
type archState struct {
	lits ltab[uint64]
	// recent are the last literals by a hash of their value, good while
	// gen is the compile's (archReset): a compile's repeats of one -- its
	// code's address, a routine's -- found without the map's hashing.
	recent [64]struct {
		v   uint64
		l   Label
		gen uint32
	}
	gen uint32
}

func (c *Compiler) archReset() {
	// No pool: a function's code is within every branch's reach but past
	// a megabyte's, which a compile makes with pools (Compile).
	c.a.Unpooled = !c.unsized
	c.arch.gen++
	c.arch.lits.reset(&c.tz)
}

// archCode is the assembler's code, a view of its buffer (FinishView): the
// compile's until its next, as amd64's is.
func (c *Compiler) archCode() ([]byte, error) { return c.a.FinishView() }

// litOff is dst = base+off, base a literal shared by every use of it (the
// template's code's first instruction, a tool's counts) and off added:
// one literal of the base, not one of each sum.
func (c *Compiler) litOff(dst Reg, base, off uint64) {
	c.lit(dst, base)
	if off != 0 {
		c.a.AddImm(dst, dst, int64(off), true)
	}
}

// archBytesPerInsn is the code bytes reserved per instruction on arm64:
// enough for dense global/index functions (Mandreel averages ~174 B/i,
// peaking near 203 B/i) so batch buffers and assembler buffers do not
// zone-grow on first runs.
const archBytesPerInsn = 208

// archReserve makes the assembler's buffers ready for n instructions'
// code (reserve): archBytesPerInsn bytes, 12 labels and 14 fixups an
// instruction, and a function's headroom past a piece's -- 1,024 bytes,
// 64 labels and 64 fixups -- for a small one, whose few instructions can
// need more each than a large function's average.
// Unpooled is set first, as archReset sets it after, for the reservation
// to leave out the pools' queues where the code has none.
func (c *Compiler) archReserve(n int) {
	c.a.Unpooled = !c.unsized
	need := archBytesPerInsn*n + pieceBytes + 1024
	// The code made in the room CompileInto's buffer has, where its end
	// is at a word's boundary.
	if d := c.into; d != nil && len(*d)&3 == 0 && cap(*d)-len(*d) >= need {
		c.a.ReserveInto(&c.z, (*d)[len(*d):len(*d)], 12*n+pieceLabels+64, 14*n+pieceFixups+64)
		return
	}
	c.a.ReserveIn(&c.z, need, 12*n+pieceLabels+64, 14*n+pieceFixups+64)
}

// condReach is a conditional branch's reach, a megabyte either way, which
// a branch in code without pools must be within.
const condReach = 1 << 20

// archPastReach reports whether n instructions' code, at 136 bytes an
// instruction, about the most a large function of the suites needs
// (archReserve reserves more, for headroom), is past a conditional
// branch's reach: compiled without pools, such a function's code had a
// branch past it, and was compiled again with them (Compile), twice the
// compile's work.
func (c *Compiler) archPastReach(n int) bool { return 136*n+pieceBytes > condReach }

// archFinish places the tables no pool has placed, after the cold code.
func (c *Compiler) archFinish() { c.a.Tables() }

// archSteps is 0: the assembler's Finish walks its fixups once, and lays
// its pools as it goes (Stats' Steps).
func (c *Compiler) archSteps() int { return 0 }

// lit is dst = v, a 64-bit word, an address most often: one load of a
// word the compile lays once for every load of it.
func (c *Compiler) lit(dst Reg, v uint64) {
	a := &c.a
	if v < 1<<16 {
		a.MovImm(dst, v)
		return
	}
	// The last literals by a hash of their value, the map behind them.
	h := &c.arch.recent[(v^v>>17^v>>31)&uint64(len(c.arch.recent)-1)]
	if h.gen == c.arch.gen && h.v == v {
		a.LoadTable(dst, h.l)
		return
	}
	hv := hash64(v)
	l, ok := c.arch.lits.get(v, hv)
	if !ok {
		l = c.litTable(v)
		c.arch.lits.put(v, hv, l)
	}
	h.v, h.l, h.gen = v, l, c.arch.gen
	a.LoadTable(dst, l)
}

// litUnique is lit of a value the compile loads once -- an address of
// the instruction's own, its lattice byte or its global site's epoch --
// which no other load shares: its table made at once, not looked up.
func (c *Compiler) litUnique(dst Reg, v uint64) {
	// Its MOVZ and MOVKs: an address's three, no load of a pool's word,
	// whose table, label and fixup a compile makes and places for each.
	c.a.MovImm(dst, v)
}

// litTable is a table of the word v.
func (c *Compiler) litTable(v uint64) Label {
	var b [8]byte
	for i := range b {
		b[i] = byte(v >> (8 * i))
	}
	return c.a.Table(b[:])
}

// trap is an instruction that faults (UDF), past the last instruction.
func (c *Compiler) trap() { c.a.Data([]byte{0, 0, 0, 0}) }

// words lays v, data the code reads, at l, aligned to 8 bytes.
func (c *Compiler) words(l Label, v ...uint64) {
	a := &c.a
	for a.Len()%8 != 0 {
		a.Data([]byte{0x1f, 0x20, 0x03, 0xd5})
	}
	a.Bind(l)
	a.Data64(v...)
}

// ldSlot and ldPtr are dst = register r's number word and its pointer
// word, in the frame.
func (c *Compiler) ldSlot(dst Reg, r uint16) { c.a.Load(dst, rgs, slotOff(r)) }

func (c *Compiler) ldPtr(dst Reg, r uint16) { c.a.Load(dst, rgs, slotOff(r)+8) }

// cmpMem sets the flags for r - the 64 bits at [base + disp], by x6.
func (c *Compiler) cmpMem(r, base Reg, disp int32) {
	c.a.Load(x6, base, disp)
	c.a.Cmp(r, x6, true)
}

// isObject goes to miss where w is not an object's number word.
func (c *Compiler) isObject(w Reg, miss Label) {
	c.cmpMem(w, ctx, c.l.CtxObjBits)
	c.a.BCond(NE, miss)
}

// fconst is x = the int v, a number: FMOV's immediate where it has one,
// else made of the integer.
func (c *Compiler) fconst(x XReg, v int64) {
	a := &c.a
	if v == 0 {
		a.FMovToF(x, xzr)
		return
	}
	if imm, ok := a64.FloatImm(math.Float64bits(float64(v))); ok {
		a.FMovImm(x, imm)
		return
	}
	a.MovImm(x6, uint64(v))
	a.Scvtf(x, x6, true)
}

// testMarking goes to marking while the collector marks: the barrier flag
// the last return from Go read.
func (c *Compiler) testMarking(marking Label) { c.a.Cbnz(wbf, marking, false) }

// storeCall jumps to the context's routine at ctx+store, which stores x1
// at [x0] through the collector's barrier, its way back, cont, in x16;
// every register but the pinned ones, which the caller puts back from the
// context, is gone after it, and the barrier flag is read again.
func (c *Compiler) storeCall(cont Label) {
	a := &c.a
	a.AdrJump(x16, cont)
	a.Load(x17, ctx, c.l.CtxStore)
	a.Br(x17)
}

// link is lnk = back, the way back of a routine jumped to next.
func (c *Compiler) link(back Label) { c.a.AdrJump(lnk, back) }

// raw emits one instruction's word.
func (c *Compiler) raw(w uint32) { c.a.Word(w) }

// eorAsr63 is dst = n ^ (n >> 63), arithmetic: n's bits, negated where n
// is negative (EOR, shifted register).
func (c *Compiler) eorAsr63(dst, n Reg) {
	c.raw(0xCA800000 | uint32(n)<<16 | 63<<10 | uint32(n)<<5 | uint32(dst))
}

func init() {
	coldFns[ckEntry] = (*Compiler).layEntry
	coldFns[ckTypedOutZero] = (*Compiler).layTypedOutZero
	coldFns[ckTypedDivZero] = (*Compiler).layTypedDivZero
	coldFns[ckTypedOutNaN] = (*Compiler).layTypedOutNaN
	coldFns[ckSpillOf] = (*Compiler).laySpillOf
	coldFns[ckLoadDone] = (*Compiler).layLoadDone
	coldFns[ckLoadFail] = (*Compiler).layLoadFail
	coldFns[ckSpillRoutine] = (*Compiler).laySpillRoutine
	coldFns[ckIndexTypedStore] = (*Compiler).layIndexTypedStore
	coldFns[ckJmpTo] = (*Compiler).layJmpTo
	coldFns[ckIndexLearn] = (*Compiler).layIndexLearn
	coldFns[ckIndexTyped] = (*Compiler).layIndexTyped
	coldFns[ckLengthStr] = (*Compiler).layLengthStr
	coldFns[ckStepBound] = (*Compiler).layStepBound
	coldFns[ckSetPropOther] = (*Compiler).laySetPropOther
	coldFns[ckTypeofOdd] = (*Compiler).layTypeofOdd
	coldFns[ckStepEnd] = (*Compiler).layStepEnd
	coldFns[ckCharCodeWide] = (*Compiler).layCharCodeWide
	coldFns[ckBigStoreWide] = (*Compiler).layBigStoreWide
	coldFns[ckBigWordsWide] = (*Compiler).layBigWordsWide
	coldFns[ckZeroWords] = (*Compiler).layZeroWords
	coldFns[ckClearRoutine] = (*Compiler).layClearRoutine
	coldFns[ckPrimRoutine] = (*Compiler).layPrimRoutine
	coldFns[ckProtoRoutine] = (*Compiler).layProtoRoutine
	coldFns[ckMegaWriteRoutine] = (*Compiler).layMegaWriteRoutine
	coldFns[ckMegaRoutine] = (*Compiler).layMegaRoutine
	coldFns[ckTypedRoutine] = (*Compiler).layTypedRoutine
	coldFns[ckTypedStoreRoutine] = (*Compiler).layTypedStoreRoutine
	coldFns[ckAppendRoutine] = (*Compiler).layAppendRoutine
	coldFns[ckStrEqRoutine] = (*Compiler).layStrEqRoutine
	coldFns[ckSetRoutine] = (*Compiler).laySetRoutine
	coldFns[ckSlotStoreRoutine] = (*Compiler).laySlotStoreRoutine
	coldFns[ckLearnRoutine] = (*Compiler).layLearnRoutine
	coldFns[ckWide32Routine] = (*Compiler).layWide32Routine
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
	coldFns[ckDictRoutine] = (*Compiler).layDictRoutine
	coldFns[ckDictWriteRoutine] = (*Compiler).layDictWriteRoutine
	coldFns[ckDictMissRoutine] = (*Compiler).layDictMissRoutine
	coldFns[ckDictWriteMissRoutine] = (*Compiler).layDictWriteMissRoutine
	coldFns[ckDictHolder] = (*Compiler).layDictHolder
	coldFns[ckEpochs] = (*Compiler).layEpochs
}

// archRelease lets go of what the architecture's state holds of the zone.
func (c *Compiler) archRelease() { c.arch.lits = ltab[uint64]{} }
